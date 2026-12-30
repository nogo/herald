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
	"strings"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/approval"
	"github.com/nogo/herald/internal/helper"
)

type server struct {
	dir, id, inbox, origin, helperSocket, routes string
	reviews                                      approval.Paths
	out                                          io.Writer
	settle                                       time.Duration // wait before checking that a started app still runs
}

const usage = `Herald · one server, one approval inbox

  herald install --help      Set up a fresh Linux server
  herald upgrade             Update an existing Herald 6 installation
  herald init                Create the bare server repository
  herald approve SHA         Confirm a local infrastructure proposal
  herald review [ID]         Review a pending request on a local-only host
  herald enroll              Issue a one-time registration code
  herald status              Show approvals and last deployment results
  herald sync                Reconcile approved infrastructure
  herald deploy STACK        Request a release or resume a stopped stack
  herald down STACK          Stop and hold a stack
  herald secret --help       Manage encrypted secrets
  herald helper --help       Manage the privileged helper
  herald version             Show build information`

func setting(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func Run(parent context.Context, args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		fmt.Println(usage)
		return nil
	}
	s := server{
		dir:          setting("HERALD_DIR", "/var/lib/herald-server"),
		id:           os.Getenv("HERALD_SERVER"),
		origin:       os.Getenv("HERALD_ORIGIN"),
		inbox:        setting("HERALD_INBOX", "/run/herald-inbox"),
		helperSocket: helper.DefaultSocket,
		routes:       os.Getenv("HERALD_ROUTES"),
		reviews:      approval.Paths{State: setting("HERALD_REVIEW_STATE", "/var/lib/herald-review"), Inbox: setting("HERALD_PENDING", "/var/lib/herald-requests/pending.json"), Decisions: setting("HERALD_DECISIONS", "/var/lib/herald-decisions")},
		out:          os.Stdout,
		settle:       helper.SettleTime,
	}
	// SSH hooks and systemd get explicit settings. Operator commands can
	// also read the same root-owned settings without sourcing a shell file.
	if s.dir == "/var/lib/herald-server" {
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
	}
	if len(args) <= 2 && (args[0] == "review" || args[0] == "approve") {
		return s.reviewLocal(parent, args)
	}
	if s.origin == "local" && (args[0] == "enroll" || args[0] == "approvals" || args[0] == "webhook") {
		return errors.New("HTTP services are disabled on a local-only host")
	}
	if len(args) == 1 && args[0] == "webhook" {
		return s.webhook()
	}
	if len(args) == 1 && args[0] == "enroll" {
		return s.reviews.Enrollment(s.out)
	}
	if len(args) == 1 && args[0] == "approvals" {
		return s.serve()
	}
	if !nameOK(s.id) || !filepath.IsAbs(s.dir) || (s.origin != "local" && !validOrigin(s.origin)) {
		return errors.New("set HERALD_SERVER and HERALD_ORIGIN (https://host) and use absolute paths")
	}
	if os.Geteuid() == 0 {
		return errors.New("run this command as the unprivileged herald worker")
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	if len(args) == 1 {
		switch args[0] {
		case "init":
			return s.init(ctx)
		case "check-push":
			return s.checkPush(ctx, os.Stdin)
		case "status":
			return s.status()
		case "receive", "sync", "drain":
			return s.locked(ctx, args[0], "")
		}
	}
	if len(args) == 2 && nameOK(args[1]) && (args[0] == "deploy" || args[0] == "down") {
		return s.locked(ctx, args[0], args[1])
	}
	return fmt.Errorf("unknown command or arguments\n%s", usage)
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
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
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
