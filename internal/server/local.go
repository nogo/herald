package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/approval"
	"golang.org/x/term"
)

const infrastructure = "Infrastructure"

var shortSHA = regexp.MustCompile(`^[a-fA-F0-9]{7,40}$`)

// local reports whether the operator approves in a root terminal. Such a host
// has no web origin, and the installer writes "local" in its place.
func (s server) local() bool { return s.origin == "local" }

func (s server) reviewLink(r approval.Request) string {
	if !s.local() {
		return s.origin + "/#" + r.ID
	}
	if r.Kind == infrastructure && objectPattern.MatchString(r.Revision) {
		return "sudo herald approve " + r.Revision[:12]
	}
	return "sudo herald review " + r.ID
}

// Ask Git as the worker, never as root. A branch or tag with a hex name
// must not select a different revision than the object prefix.
func (s server) resolveSHA(ctx context.Context, prefix string) (string, error) {
	if !shortSHA.MatchString(prefix) {
		return "", errors.New("supply 7 to 40 hexadecimal digits of the infrastructure commit")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	prefix = strings.ToLower(prefix)
	c := exec.CommandContext(ctx, "runuser", "-u", "herald", "--", "/usr/bin/git", "--git-dir="+s.repo(), "rev-parse", "--disambiguate="+prefix)
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	raw, err := read(c, 41)
	full := strings.TrimSpace(raw)
	if err != nil || !objectPattern.MatchString(full) || !strings.HasPrefix(full, prefix) {
		return "", errors.New("unknown or ambiguous commit, sudo herald shows the open request")
	}
	return full, nil
}

// The host authenticates the operator. Read worker-controlled files only
// after dropping root, using the same account as the web approval service.
func (s server) reviewLocal(ctx context.Context, args []string) error {
	if !s.local() || s.dir != defaultDir {
		return errors.New("this server takes approvals on its passkey page: " + s.origin)
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("review needs an interactive terminal")
	}
	if os.Geteuid() == 0 {
		if args[0] == "approve" {
			full, err := s.resolveSHA(ctx, args[1])
			if err != nil {
				return err
			}
			args = []string{"approve", full}
		}
		// The answer has to come from the terminal itself. This account runs
		// nothing else on a server without the web page.
		c := as(ctx, reviewer, args...)
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := c.Run(); err != nil {
			return explained(err)
		}
		return s.handOver(ctx, worker, "follow")
	}
	u, err := user.Current()
	if err != nil || u.Username != reviewer {
		return rootHint(args)
	}
	lock, err := os.Open(s.reviews.State)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another review is active")
	}
	var id, sha string
	if args[0] == "approve" {
		sha = args[1]
		if !objectPattern.MatchString(sha) {
			return errors.New("expected a resolved infrastructure revision")
		}
	} else if len(args) == 2 {
		id = args[1]
	}
	return s.confirm(id, sha, os.Stdin)
}

func (s server) confirm(id, sha string, in io.Reader) error {
	items, err := s.reviews.List()
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return errors.New("no pending requests")
	}
	for _, r := range items {
		s.width = max(s.width, len(r.Stack))
	}
	for _, r := range items {
		if !reviewable(r.Kind+r.Stack+r.ID+r.Revision+r.Base+r.Detail) || !objectPattern.MatchString(r.Revision) {
			return errors.New("invalid request")
		}
		if sha != "" && (r.Kind != infrastructure || r.Revision != sha) {
			continue
		}
		if id == "" && sha == "" && len(items) > 1 {
			s.tell(s.requestNews(r))
			continue
		}
		if id != "" && r.ID != id {
			continue
		}
		base := r.Base
		if base == "" {
			base = "none, this is the first approval"
		}
		fmt.Fprintf(s.out, "%s · %s\nBase     %s\nRevision %s\n\n%s\n", r.Kind, s.orange(r.Stack), base, r.Revision, s.diff(r.Detail))
		short := r.Revision[:12]
		if sha != "" {
			fmt.Fprint(s.out, "Approve this infrastructure revision? Type yes to proceed.\n> ")
		} else {
			fmt.Fprintf(s.out, "Type approve %s or reject %s. Enter cancels.\n> ", short, short)
		}
		line, err := bufio.NewReader(io.LimitReader(in, 128)).ReadString('\n')
		if errors.Is(err, io.EOF) {
			return errCancelled
		}
		if err != nil {
			return err
		}
		action, revision, _ := strings.Cut(strings.TrimSpace(line), " ")
		if sha != "" {
			if strings.TrimSpace(line) != "yes" {
				return errCancelled
			}
			action = "approve"
		} else if revision != short || action != "approve" && action != "reject" {
			return errCancelled
		}
		if err := s.reviews.Decide(r, action); err != nil {
			return err
		}
		fmt.Fprintln(s.out, "\nDecision submitted, waiting for the worker.")
		return nil
	}
	// Success means a decision, and the caller then waits for its result.
	if id == "" && sha == "" {
		return errors.New("choose one of these requests")
	}
	return errors.New("request expired or superseded, sudo herald shows the open ones")
}

var errCancelled = errors.New("cancelled, nothing changed")

// follow waits until the worker has applied every decision, then shows the
// result. The decision itself started the worker through its path unit.
func (s server) follow(ctx context.Context) error {
	told := map[string]time.Time{}
	for busy := time.Now(); ; {
		j, active, err := s.snapshot()
		if err != nil {
			return err
		}
		open, err := os.ReadDir(s.reviews.Decisions)
		if err != nil {
			return err
		}
		for _, name := range slices.Sorted(maps.Keys(j.Records)) {
			if r := j.Records[name]; r.Outcome == "pending" && active && !r.At.Equal(told[name]) {
				s.say(name, "deploying")
				told[name] = r.At
			}
		}
		if active {
			busy = time.Now()
		} else if len(open) == 0 && !j.Owed.any() {
			break
		} else if time.Since(busy) > s.patience {
			if len(open) > 0 {
				return errors.New("the worker did not start, see sudo systemctl status herald.drain.path herald.drain.service")
			}
			break // status tells what the worker left
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	fmt.Fprintln(s.out)
	return s.status(ctx, false)
}
