// Herald runs one operation per invocation. Git and systemd own the listeners.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/approval"
	"github.com/nogo/herald/internal/helper"
	"golang.org/x/term"
)

const (
	defaultDir       = "/var/lib/herald-server"
	defaultCaddyfile = "/etc/herald/Caddyfile"
)

type server struct {
	dir, id, inbox, origin, helperSocket, routes string
	caddyfile                                    string // the operator's part of the Caddy config
	github                                       string // where commit statuses go
	reviews                                      approval.Paths
	out                                          io.Writer
	limit                                        time.Duration // what one stack may take, so that the next one gets its turn
	queue                                        time.Duration // how long an operation waits for another one to end
	settle                                       time.Duration // wait before checking that a started app still runs
	patience                                     time.Duration // how long follow waits for an idle worker
	terminal, color                              bool
	width                                        int // aligns the names of several stacks
}

func setting(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func Run(parent context.Context, args []string) error {
	s := server{
		dir:          setting("HERALD_DIR", defaultDir),
		id:           os.Getenv("HERALD_SERVER"),
		origin:       os.Getenv("HERALD_ORIGIN"),
		inbox:        setting("HERALD_INBOX", "/run/herald-inbox"),
		helperSocket: helper.DefaultSocket,
		routes:       os.Getenv("HERALD_ROUTES"),
		reviews:      approval.Paths{State: setting("HERALD_REVIEW_STATE", "/var/lib/herald-review"), Inbox: setting("HERALD_PENDING", "/var/lib/herald-requests/pending.json"), Decisions: setting("HERALD_DECISIONS", "/var/lib/herald-decisions")},
		caddyfile:    defaultCaddyfile,
		github:       "https://api.github.com",
		out:          os.Stdout,
		limit:        15 * time.Minute,
		queue:        30 * time.Minute,
		settle:       helper.SettleTime,
		patience:     30 * time.Second,
	}
	// See no-color.org and bixense.com/clicolors.
	s.terminal = term.IsTerminal(int(os.Stdout.Fd())) || setting("CLICOLOR_FORCE", "0") != "0"
	s.color = s.terminal && os.Getenv("NO_COLOR") == ""

	// Answer questions about the commands first. They need no installed server.
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if name == "help" || name == "-h" || name == "--help" {
		s.help()
		return nil
	}
	v, ok := find(name)
	if name != "" {
		if !ok {
			return fmt.Errorf("unknown command %q, herald help lists all commands", name)
		}
		if slices.Contains(args[1:], "--help") || slices.Contains(args[1:], "-h") {
			s.explain(v)
			return nil
		}
		if !v.takes(len(args) - 1) {
			return errors.New("usage: " + v.usage())
		}
	}
	if err := s.readSettings(); err != nil {
		return err
	}
	if name == "" {
		return s.home(parent)
	}
	return s.run(parent, v, args)
}

// SSH hooks and systemd get explicit settings. Operator commands can also read
// the same root-owned settings without sourcing a shell file.
func (s *server) readSettings() error {
	if s.dir != defaultDir {
		return nil
	}
	data, err := os.ReadFile("/etc/herald/server")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "HERALD_SERVER":
			s.id = value
		case "HERALD_ORIGIN":
			s.origin = value
		case "HERALD_ROUTES":
			s.routes = value
		}
	}
	return nil
}

// home is herald without a command. Whoever may read the journal gets the
// news, everyone else the list of commands.
func (s server) home(ctx context.Context) error {
	switch {
	case s.id == "":
	case s.dir != defaultDir || !needsRoot(worker):
		return s.status(ctx, true)
	case os.Geteuid() == 0:
		return s.handOver(ctx, worker)
	}
	s.help()
	return nil
}

func (s server) run(ctx context.Context, v verb, args []string) error {
	if s.id == "" && s.dir == defaultDir {
		return errors.New("no Herald server on this machine, see herald install --help")
	}
	if v.account == reviewer && v.name != "enroll" {
		return s.reviewLocal(ctx, args)
	}
	if s.local() && (v.name == "enroll" || v.name == "approvals" || v.name == "webhook") {
		return errors.New("this server takes approvals in the terminal and has no HTTP services")
	}
	if v.account != "" && s.dir == defaultDir && needsRoot(v.account) {
		if os.Geteuid() != 0 {
			return rootHint(args)
		}
		return s.handOver(ctx, v.account, args...)
	}
	switch v.name {
	case "webhook":
		return s.webhook()
	case "enroll":
		if err := s.reviews.Enrollment(s.out); err != nil {
			return err
		}
		fmt.Fprintln(s.out, s.orange("→")+" "+s.origin)
		return nil
	case "approvals":
		return s.serve()
	}
	if !nameOK(s.id) || !filepath.IsAbs(s.dir) || (!s.local() && !validOrigin(s.origin)) {
		return errors.New("set HERALD_SERVER and HERALD_ORIGIN (https://host) and use absolute paths")
	}
	if os.Geteuid() == 0 {
		return errors.New("run this command as the unprivileged herald worker")
	}
	switch v.name {
	case "init":
		return s.init(ctx)
	case "check-push":
		return s.checkPush(ctx, os.Stdin)
	case "status":
		return s.status(ctx, false)
	case "follow":
		return s.follow(ctx)
	case "receive", "sync", "drain":
		return s.locked(ctx, v.name, "")
	case "deploy", "down":
		if !nameOK(args[1]) {
			return fmt.Errorf("%q is not a stack name", args[1])
		}
		return s.locked(ctx, v.name, args[1])
	}
	return errors.New("run it through the herald binary: " + v.usage())
}

func (s server) serve() error {
	handler, err := approval.Handler(s.reviews, s.origin)
	if err != nil {
		return err
	}
	socket := os.NewFile(3, "approval socket")
	if socket == nil {
		return errors.New("start approvals with herald.approvals.socket")
	}
	ln, err := net.FileListener(socket)
	socket.Close()
	if err != nil {
		return err
	}
	defer ln.Close()
	if ln.Addr().Network() != "unix" {
		return errors.New("approvals require a Unix socket")
	}
	srv := http.Server{Handler: handler, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	return srv.Serve(ln)
}

func (s server) locked(ctx context.Context, operation, stack string) error {
	f, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	end := time.After(s.queue)
	for try := 0; ; try++ {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			break
		}
		if try == 5 { // herald status also takes the lock, but only for a moment
			fmt.Fprintln(s.out, "  another operation runs, waiting for it to end")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-end:
			return errors.New("another operation still runs after " + span(s.queue) + ". When it is done, run sudo herald sync, or your command again")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err != nil {
		return err
	}
	if operation == "down" {
		return s.down(ctx, stack)
	}
	return s.reconcile(ctx, operation, stack)
}

// Git hooks export their repository and quarantine. Only Git inspecting
// the incoming commit may use them. App fetches must use a separate repo.
func command(ctx context.Context, bin string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, bin, args...)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			c.Env = append(c.Env, v)
		}
	}
	c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1")
	// Docker ends a build only when it is asked. After a kill the build goes on.
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) }
	c.WaitDelay = 10 * time.Second
	return c
}

func save(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".next-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync() // an empty journal after a power cut would block every operation
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
