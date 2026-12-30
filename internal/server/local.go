package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"regexp"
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
		return "herald approve " + r.Revision[:12]
	}
	return "herald review " + r.ID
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
		return "", errors.New("unknown or ambiguous Git object, check herald status and use a longer SHA")
	}
	return full, nil
}

// The host authenticates the operator. Read worker-controlled files only
// after dropping root, using the same account as the web approval service.
func (s server) reviewLocal(ctx context.Context, args []string) error {
	if !s.local() || s.dir != "/var/lib/herald-server" {
		return errors.New("use the configured passkey page")
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("review needs an interactive terminal")
	}
	if args[0] == "approve" && len(args) != 2 {
		return errors.New("usage: herald approve SHA")
	}
	if os.Geteuid() == 0 {
		if args[0] == "approve" {
			full, err := s.resolveSHA(ctx, args[1])
			if err != nil {
				return err
			}
			args = []string{"approve", full}
		}
		c := exec.CommandContext(ctx, "runuser", append([]string{"-u", "hreview", "--", "/usr/local/bin/herald"}, args...)...)
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
		return c.Run()
	}
	u, err := user.Current()
	if err != nil || u.Username != "hreview" {
		return errors.New("run herald review as root in your operator session")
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
		if !reviewable(r.Kind+r.Stack+r.ID+r.Revision+r.Base+r.Detail) || !objectPattern.MatchString(r.Revision) {
			return errors.New("invalid request")
		}
		if sha != "" && (r.Kind != infrastructure || r.Revision != sha) {
			continue
		}
		if id == "" && sha == "" && len(items) > 1 {
			fmt.Fprintln(s.out, r.Stack, r.Revision, s.reviewLink(r))
			continue
		}
		if id != "" && r.ID != id {
			continue
		}
		fmt.Fprintf(s.out, "%s · %s\nBase %s\nRevision %s\n\n%s\n", r.Kind, r.Stack, r.Base, r.Revision, r.Detail)
		short := r.Revision[:12]
		if sha != "" {
			fmt.Fprint(s.out, "Approve this infrastructure revision? Type yes to proceed.\n> ")
		} else {
			fmt.Fprintf(s.out, "Type approve %s or reject %s. Enter cancels.\n> ", short, short)
		}
		line, err := bufio.NewReader(io.LimitReader(in, 128)).ReadString('\n')
		if err != nil {
			return err
		}
		action, revision, _ := strings.Cut(strings.TrimSpace(line), " ")
		if sha != "" {
			if strings.TrimSpace(line) != "yes" {
				return errors.New("cancelled")
			}
			action = "approve"
		} else if revision != short || action != "approve" && action != "reject" {
			return errors.New("cancelled")
		}
		if err := s.reviews.Decide(r, action); err != nil {
			return err
		}
		fmt.Fprintln(s.out, "Decision submitted. Check herald status for the result.")
		return nil
	}
	if id == "" && sha == "" {
		return nil
	}
	return errors.New("request expired or superseded")
}
