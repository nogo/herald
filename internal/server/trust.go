package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nogo/herald/internal/atomicfile"
)

var objectPattern = regexp.MustCompile("^[a-f0-9]{40}$")

func (s server) repo() string { return filepath.Join(s.dir, "server.git") }

func (s server) init(ctx context.Context) error {
	if err := atomicfile.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	if err := os.Mkdir(s.repo(), 0700); err != nil {
		return fmt.Errorf("creating a fresh server repo: %w", err)
	}
	if err := command(ctx, "git", "init", "--bare", "--object-format=sha1", "-b", "main", s.repo()).Run(); err != nil {
		return err
	}
	if err := atomicfile.SyncDir(s.dir); err != nil {
		return err
	}
	if err := atomicfile.SyncDir(s.repo()); err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\\''") + "'" }
	prefix := "#!/bin/sh\nexport HERALD_DIR=" + quote(s.dir) + " HERALD_SERVER=" + quote(s.id) + " HERALD_ORIGIN=" + quote(s.origin) + " HERALD_PENDING=" + quote(s.reviews.Inbox) + " HERALD_DECISIONS=" + quote(s.reviews.Decisions) + " HERALD_ROUTES=" + quote(s.routes) + "\nexec " + quote(binary) + " "
	for hook, action := range map[string]string{"pre-receive": "check-push", "post-receive": "receive"} {
		if err := atomicfile.Write(filepath.Join(s.repo(), "hooks", hook), []byte(prefix+action+"\n"), 0700); err != nil {
			return err
		}
	}
	fmt.Fprintln(s.out, s.repo())
	return nil
}

func (s server) git(ctx context.Context, args ...string) *exec.Cmd {
	c := command(ctx, "git", append([]string{"--git-dir=" + s.repo()}, args...)...)
	for _, key := range []string{"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_QUARANTINE_PATH"} {
		if val := os.Getenv(key); val != "" {
			c.Env = append(c.Env, key+"="+val)
		}
	}
	return c
}

var errTooLong = errors.New("input exceeds size limit")

// capped collects what a command prints. A write past the limit fails, which
// closes the output and so ends the command.
type capped struct {
	data  []byte
	limit int64
}

func (c *capped) Write(p []byte) (int, error) {
	if int64(len(c.data)+len(p)) > c.limit {
		c.limit = -1 // what fits after a gap would look complete
		return 0, errTooLong
	}
	c.data = append(c.data, p...)
	return len(p), nil
}

// read returns what a command prints, up to limit bytes. A child of the command
// can keep the output open after it, and must not hold the worker lock with that.
func read(c *exec.Cmd, limit int64) (string, error) {
	out := capped{limit: limit}
	c.Stdout, c.WaitDelay = &out, 2*time.Second
	err := c.Run()
	if out.limit < 0 {
		return "", errTooLong
	}
	return string(out.data), err
}

func (s server) checkPush(ctx context.Context, r io.Reader) error {
	data, err := io.ReadAll(io.LimitReader(r, 513))
	if err != nil {
		return err
	}
	fields := strings.Fields(string(data))
	if len(data) > 512 || len(fields) != 3 || fields[2] != "refs/heads/main" || !objectPattern.MatchString(fields[0]) || !objectPattern.MatchString(fields[1]) || fields[1] == strings.Repeat("0", 40) {
		return errors.New("push one update to main without deleting it")
	}
	if fields[0] != strings.Repeat("0", 40) && s.git(ctx, "merge-base", "--is-ancestor", fields[0], fields[1]).Run() != nil {
		return errors.New("main only accepts fast-forward updates")
	}
	j, err := s.load()
	if err != nil {
		return err
	}
	stacks, err := s.verify(ctx, fields[1])
	if err != nil {
		return err
	}
	if len(stacks) == 0 && j.Approved == "" {
		return errors.New("this push has no stack, add stacks/NAME/stack.yml")
	}
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		if err := j.Records[name].keepsRuntime(stacks[name]); err != nil {
			return fmt.Errorf("stacks/%s: %w", name, err)
		}
	}
	if err = s.checkFiles(ctx, stacks); err != nil {
		return err
	}
	_, err = s.reviewDiff(ctx, j.Approved, fields[1])
	return err
}

func validOrigin(origin string) bool {
	return strings.HasPrefix(origin, "https://") && domainPattern.MatchString(strings.TrimPrefix(origin, "https://"))
}

var errHidden = errors.New("use UTF-8 text with LF line ends and without control or invisible characters")

// reviewable refuses text that a browser shows differently from how a parser
// reads it. YAML ends a comment at a carriage return, NEL or U+2028, while the
// approval page keeps the hidden line inside the comment. YAML does not count a
// no-break space as space, so `serve<U+00A0># text` is one value and no comment.
// Bidirectional, zero-width and blank characters reorder or hide what the
// operator approves.
func reviewable(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsFunc(text, hidden)
}

func hidden(r rune) bool {
	switch r {
	case '\n', '\t', ' ':
		return false
	case '\u2800': // the braille blank, which Unicode counts as a symbol
		return true
	}
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Zs, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// visible spells out what reviewable refuses. A stack directory may hold a
// README with CRLF or emoji, and the diff must still show and delete it.
func visible(text string) string {
	var b strings.Builder
	for len(text) > 0 {
		r, size := utf8.DecodeRuneInString(text)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "<0x%02X>", text[0])
		case hidden(r):
			fmt.Fprintf(&b, "<%U>", r)
		default:
			b.WriteString(text[:size])
		}
		text = text[size:]
	}
	return b.String()
}
