package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/approval"
)

// The herald's trumpet with its banner. The site shows the same drawing, change
// both together.
var trumpet = [...]string{
	" c===========<]",
	"      | H |",
	"      |   |",
	`      \___/`,
}

// news is what Herald says about one stack: a line, the details under it and
// the commands to run next.
type news struct {
	name, text string
	more, next []string
	needsYou   bool
	failed     bool // the exit code tells scripts
}

func (s server) paint(code, text string) string {
	if !s.color {
		return text
	}
	return "\033[" + code + "m" + text + "\033[0m"
}

// orange means Herald itself, or something that needs you. It is the color of
// the site.
func (s server) orange(text string) string { return s.paint("38;5;209", text) }

// announce prints the opening lines. A terminal shows them next to the trumpet
// when art is set.
func (s server) announce(art bool, lines ...string) {
	for i, drawing := range trumpet {
		var line string
		if i < len(lines) {
			line = lines[i]
		}
		if art && s.terminal {
			line = strings.TrimRight(s.orange(drawing)+strings.Repeat(" ", 18-len(drawing))+line, " ")
		} else if line == "" {
			continue
		}
		fmt.Fprintln(s.out, line)
	}
	fmt.Fprintln(s.out)
}

func (s server) tell(n news) {
	width := max(s.width, len(n.name))
	name := fmt.Sprintf("%-*s", width, n.name)
	if n.needsYou {
		name = s.orange(name)
	}
	fmt.Fprintf(s.out, "  %s   %s\n", name, n.text)
	indent := strings.Repeat(" ", width+5)
	for _, line := range n.more {
		fmt.Fprintln(s.out, indent+line)
	}
	for _, command := range n.next {
		fmt.Fprintln(s.out, indent+s.orange("→")+" "+command)
	}
}

func (s server) say(name, text string) { s.tell(news{name: name, text: text}) }

// short names a commit or an image digest by its first digits.
func short(version string) string {
	if _, digest, ok := strings.Cut(version, "@sha256:"); ok {
		version = digest
	}
	return version[:min(len(version), 7)]
}

func span(d time.Duration) string {
	switch d = d.Round(time.Minute); {
	case d < time.Hour:
		return fmt.Sprintf("%d min", max(1, int(d.Minutes())))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
}

// ago starts with a space, and is empty for a result without a time. Journals
// from before Herald noted the time have such results.
func ago(t time.Time) string {
	switch d := time.Since(t); {
	case t.IsZero():
		return ""
	case d < time.Minute:
		return " just now"
	default:
		return " " + span(d) + " ago"
	}
}

func (s server) requestNews(r approval.Request) news {
	what, renew := "release ", "sudo herald deploy "+r.Stack
	if r.Kind == infrastructure {
		what, renew = "infrastructure ", "sudo herald sync"
	}
	what += short(r.Revision)
	left := time.Until(r.Expires)
	if left <= 0 {
		return news{name: r.Stack, text: what + " expired without a decision", next: []string{renew}, needsYou: true}
	}
	return news{name: r.Stack, text: what + " waits for approval, " + span(left) + " left", next: []string{s.reviewLink(r)}, needsYou: true}
}

// approved reads the stacks of the approved infrastructure, and says which names
// it does not have any more. Best effort: if the commit cannot be read, no stack
// counts as gone, and the journal is still right about everything else.
func (s server) approved(ctx context.Context, j journal) (stacks map[string]stack, gone func(name string) bool) {
	stacks, err := s.verify(ctx, j.Approved)
	return stacks, func(name string) bool { _, ok := stacks[name]; return err == nil && !ok }
}

// recordNews says how the last operation on a stack ended. It does not know
// whether the app still runs. active says that a worker is busy now, and gone
// that the approved infrastructure has no such stack, so only down works.
func recordNews(name string, r record, active, gone bool) news {
	const left = "no longer in the infrastructure"
	deploy, down := "sudo herald deploy "+name, "sudo herald down "+name
	n := news{name: name, text: r.Outcome}
	if r.Version != "" {
		n.more = []string{"last good " + short(r.Version)}
	}
	if gone {
		deploy = down
		switch r.Outcome {
		case "awaiting approval", "rejected", "approval expired", "approval superseded":
			// The release does not matter any more, only what still runs.
			n.text = left
			if r.Version != "" && !r.Held {
				n.next = []string{down}
			}
			return n
		}
	}
	// interrupted is work that no worker does any more.
	interrupted := func(text, command string) {
		if !active {
			n.text, n.next, n.needsYou, n.failed = text, []string{command}, true, true
		}
	}
	broken := func(text, command string) {
		lines := strings.Split(r.Reason, "\n")
		n.text = text + ago(r.At)
		if lines[0] != "" {
			n.text += ": " + lines[0]
		}
		n.more = append(lines[1:], n.more...)
		if r.LogCommand != "" {
			n.next = append(n.next, r.LogCommand)
		}
		n.next, n.needsYou, n.failed = append(n.next, command), true, true
	}
	switch r.Outcome {
	case "deployed":
		n.text, n.more = "deployed "+short(r.Version)+ago(r.At), nil
		if gone {
			n.text, n.next = n.text+", "+left, []string{down}
		}
	case "stopped":
		n.text, n.more = "stopped"+ago(r.At)+", "+deploy+" resumes it", nil
		if gone {
			n.text = "stopped" + ago(r.At) + ", " + left
		}
	case "rejected":
		n.text = "release " + short(r.Rejected) + " rejected" + ago(r.At)
	case "failed":
		broken("failed", deploy)
	case "stop failed":
		broken("could not be stopped", down)
	case "pending":
		n.text = "deploying"
		interrupted("deploy was interrupted"+ago(r.At), deploy)
	case "stop pending":
		n.text = "stopping"
		interrupted("stop was interrupted"+ago(r.At), down)
	case "approval expired", "approval superseded":
		n.next, n.needsYou = []string{deploy}, true
	case "awaiting approval":
		interrupted("has no open request any more", deploy)
	}
	return n
}

// serves lists the live routes of a stack. No file has all of them together.
func (r record) serves() []string {
	if r.Held {
		return nil
	}
	var lines []string
	for _, domain := range slices.Sorted(maps.Keys(r.Routes)) {
		to := r.Routes[domain].Target
		if digits.MatchString(to) {
			to = "port " + to
		}
		lines = append(lines, "https://"+domain+" to "+to)
	}
	return lines
}

// snapshot reads the journal and reports whether a worker is active. Without a
// worker it holds the lock while it reads, so that work which starts in between
// never looks interrupted.
func (s server) snapshot() (j journal, active bool, err error) {
	if f, err := os.Open(filepath.Join(s.dir, "lock")); err == nil {
		defer f.Close()
		active = errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
	}
	j, err = s.load()
	return j, active, err
}

// status announces what needs the operator first, then every other stack.
func (s server) status(ctx context.Context, art bool) error {
	j, active, err := s.snapshot()
	if err != nil {
		return err
	}
	var urgent, quiet []news
	add := func(n news) {
		if n.needsYou {
			urgent = append(urgent, n)
		} else {
			quiet = append(quiet, n)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(j.Pending)) {
		n := s.requestNews(j.Pending[key])
		if r := j.Records[key]; r.Outcome == "awaiting approval" {
			n.more = r.serves() // the request replaces the line of the record
		}
		add(n)
	}
	if j.Owed.any() && !active {
		add(news{name: s.id, text: "the worker stopped before it reached every stack", next: []string{"sudo herald sync"}, needsYou: true, failed: true})
	}
	// The hook opens the request after Git took the push. If the hook died before
	// that, the agent saw a successful push and nothing else tells the operator.
	lost := false
	if tip, err := read(s.git(ctx, "rev-parse", "refs/heads/main"), 64); err == nil {
		tip = strings.TrimSpace(tip)
		lost = tip != j.Approved && tip != j.Rejected && tip != j.Pending[""].Revision
		if lost {
			add(news{name: s.id, text: "infrastructure " + short(tip) + " was pushed, but has no request", next: []string{"sudo herald sync"}, needsYou: !active})
		}
	}
	stacks, gone := s.approved(ctx, j)
	for _, name := range slices.Sorted(maps.Keys(j.Records)) {
		r := j.Records[name]
		// The open request says it better.
		if _, open := j.Pending[name]; open && r.Outcome == "awaiting approval" {
			continue
		}
		n := recordNews(name, r, active, gone(name))
		if r.Outcome == "approval superseded" && stacks[name].Release == "manual" {
			n.text = "an approved change waits"
		}
		n.more = append(n.more, r.serves()...)
		// The worker leaves a manual stack alone, so only this line tells.
		if spec := stacks[name]; spec.Release == "manual" && r.Outcome == "deployed" && r.Inputs != spec.tree {
			n.text += ", an approved change waits"
			n.next, n.needsYou = []string{"sudo herald deploy " + name}, !active
		}
		add(n)
	}
	// A manual stack has no record until its first deploy.
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		if _, ok := j.Records[name]; !ok {
			add(news{name: name, text: "approved, but never deployed", next: []string{"sudo herald deploy " + name}, needsYou: !active})
		}
	}
	if j.Rejected != "" {
		add(news{name: s.id, text: "infrastructure " + short(j.Rejected) + " rejected"})
	}

	headline, second := "all quiet", "nothing approved yet"
	if j.Approved != "" {
		second = "infrastructure " + short(j.Approved)
	} else if len(j.Pending) == 0 && !lost {
		headline = "waiting for a push"
		add(news{name: s.id, text: "on the machine with your server repository:", next: []string{"git remote add " + s.id + " herald@" + s.host() + ":" + s.repo(), "git push " + s.id + " main"}})
	}
	if active {
		headline = "working"
	}
	switch len(urgent) {
	case 0:
	case 1:
		headline = s.orange("1 needs you")
	default:
		headline = s.orange(fmt.Sprintf("%d need you", len(urgent)))
	}
	s.announce(art, s.id+" · "+headline, second)

	all, failed := append(urgent, quiet...), false
	for _, n := range all {
		s.width = max(s.width, len(n.name))
		failed = failed || n.failed
	}
	for i, n := range all {
		if i > 0 && i == len(urgent) {
			fmt.Fprintln(s.out)
		}
		s.tell(n)
	}
	if failed {
		return Shown{errors.New("a stack failed")}
	}
	return nil
}

// host names this server for a Git remote.
func (s server) host() string {
	if name, ok := strings.CutPrefix(s.origin, "https://"); ok {
		return name
	}
	name, err := os.Hostname()
	if err != nil {
		return "SERVER"
	}
	return name
}

// diff colors added and removed lines. The text went through visible or
// reviewable before, so it cannot carry escape codes of its own.
func (s server) diff(text string) string {
	if !s.color {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			lines[i] = s.paint("1", line)
		case strings.HasPrefix(line, "+"):
			lines[i] = s.paint("32", line)
		case strings.HasPrefix(line, "-"):
			lines[i] = s.paint("31", line)
		}
	}
	return strings.Join(lines, "\n")
}
