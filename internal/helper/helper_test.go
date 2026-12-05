package helper

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/sockhttp"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newStore(t *testing.T) *secrets.Store {
	t.Helper()
	s := secrets.NewSystemStore(t.TempDir())
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	return s
}

// serve runs srv on a real Unix socket, so SO_PEERCRED identifies the test
// process, and returns a client for it.
func serve(t *testing.T, srv *Server) *http.Client {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "helper.sock")
	ln, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv.Handler(), ConnContext: srv.ConnContext}
	go hs.Serve(ln) //nolint:errcheck // ends with Close
	t.Cleanup(func() { hs.Close() })
	return sockhttp.Client(sock, 5*time.Second)
}

func post[Out any](t *testing.T, c *http.Client, op string, in any) (Out, error) {
	t.Helper()
	return sockhttp.Post[any, Out](context.Background(), c, op, in)
}

// The daemon reads and writes its own keys, never a stack's on a server
// without Docker; with Docker it is root-equivalent and reads them.
func TestPolicy_DaemonOverSocket(t *testing.T) {
	store := newStore(t)
	for k, v := range map[string]string{"herald/github_token": "gh", "budget/session": "s3cret"} {
		if err := store.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	docker := false
	srv := &Server{Store: store, DaemonUID: os.Getuid(), DaemonHasDocker: func() bool { return docker }, Logger: discard()}
	c := serve(t, srv)
	daemon := secrets.NewRemoteStoreClient(c)

	if v, err := daemon.Get("herald/github_token"); err != nil || v != "gh" {
		t.Fatalf("own key: %q, %v", v, err)
	}
	if err := daemon.Set("herald/caddy_acme_account", "acme"); err != nil {
		t.Fatalf("own key write: %v", err)
	}
	for name, err := range map[string]error{
		"get stack key":    func() error { _, err := daemon.Get("budget/session"); return err }(),
		"set stack key":    daemon.Set("budget/session", "attacker"),
		"delete stack key": daemon.Delete("budget/session"),
		"resolve stack key": func() error {
			_, _, err := daemon.Resolve([]config.SecretRef{{Key: "budget/session", Target: "S", Type: "env"}})
			return err
		}(),
	} {
		if !errors.Is(err, sockhttp.ErrRefused) {
			t.Errorf("%s: err = %v, want refused", name, err)
		}
	}
	if v, _ := store.Get("budget/session"); v != "s3cret" {
		t.Fatalf("stack secret changed to %q", v)
	}
	keys, err := daemon.List()
	if err != nil || len(keys) != 3 {
		t.Fatalf("names stay visible: %v, %v", keys, err)
	}
	missing, err := daemon.MissingRequired([]config.SecretRef{{Key: "budget/session"}, {Key: "budget/other"}})
	if err != nil || len(missing) != 1 || missing[0] != "budget/other" {
		t.Fatalf("missing = %v, %v", missing, err)
	}

	docker = true
	env, _, err := daemon.Resolve([]config.SecretRef{{Key: "budget/session", Target: "S", Type: "env"}})
	if err != nil || env["S"] != "s3cret" {
		t.Fatalf("docker daemon resolve: %v, %v", env, err)
	}
}

func TestPolicy_UnknownCallerRefused(t *testing.T) {
	srv := &Server{Store: newStore(t), DaemonUID: os.Getuid() + 1, Logger: discard()}
	c := serve(t, srv)
	if os.Getuid() == 0 {
		t.Skip("running as root: the caller is root")
	}
	_, err := post[secrets.Reply](t, c, secrets.OpList, secrets.Call{})
	if !errors.Is(err, sockhttp.ErrRefused) {
		t.Fatalf("err = %v, want refused", err)
	}
}

// Root may do everything; the policy decision is a pure function of caller
// and key, so it is tested without a root process.
func TestPolicy_Root(t *testing.T) {
	srv := &Server{DaemonHasDocker: func() bool { return false }}
	if err := srv.mayReadValue(callerRoot, "budget/session"); err != nil {
		t.Errorf("root read: %v", err)
	}
	if err := mayWrite(callerRoot, "budget/session"); err != nil {
		t.Errorf("root write: %v", err)
	}
	if err := mayWrite(callerDaemon, "budget/session"); !errors.Is(err, errRefused) {
		t.Errorf("daemon write: %v", err)
	}
}

// fakeBin puts scripts on PATH that log their argv (and stdin for
// systemd-run) to the returned file and succeed.
func fakeBin(t *testing.T, failing ...string) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	for _, name := range []string{"useradd", "usermod", "loginctl", "systemctl", "systemd-run", "nft"} {
		script := "#!/bin/sh\necho \"" + name + " $*\" >> " + log + "\n"
		if name == "systemd-run" || name == "nft" {
			script += "printf 'stdin=' >> " + log + "; cat >> " + log + "; echo >> " + log + "\n"
		}
		for _, f := range failing {
			if f == name {
				script += "echo boom >&2; exit 1\n"
			}
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func newRuntime(t *testing.T, store *secrets.Store) *Runtime {
	t.Helper()
	dir := t.TempDir()
	subuid := filepath.Join(dir, "subuid")
	if err := os.WriteFile(subuid, []byte("herald:100000:65536\nother:300000:65536\n"), 0644); err != nil {
		t.Fatal(err)
	}
	created := false
	return &Runtime{
		QuadletUsersDir: filepath.Join(dir, "users"),
		StackHomeDir:    filepath.Join(dir, "stacks"),
		SubUIDFile:      subuid,
		SubGIDFile:      filepath.Join(dir, "subgid"),
		PinFile:         filepath.Join(dir, "pinned"),
		EgressFile:      filepath.Join(dir, "egress.json"),
		ResolvConf:      filepath.Join(dir, "resolv.conf"),
		Store:           store,
		Logger:          discard(),
		lookupUser: func(name string) (*user.User, error) {
			// The first lookup misses, so the helper creates the user.
			if !created {
				created = true
				return nil, user.UnknownUserError(name)
			}
			return &user.User{Username: name, Uid: "990", Gid: "990"}, nil
		},
	}
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestApplyQuadlet_CreatesUserInstallsUnitsDeliversSecrets(t *testing.T) {
	log := fakeBin(t)
	store := newStore(t)
	if err := store.Set("mail/admin", "pw"); err != nil {
		t.Fatal(err)
	}
	rt := newRuntime(t, store)
	err := rt.applyQuadlet(context.Background(), QuadletApply{
		Stack: "mail",
		Units: map[string]string{
			"mail.container":   "[Container]\nImage=x\n[Install]\nWantedBy=default.target\n",
			"mail-data.volume": "[Volume]\n",
		},
		Secrets: []config.SecretRef{{Key: "mail/admin", Target: "admin"}, {Key: "mail/gen", Target: "gen", Generate: "hex"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := readLog(t, log)
	for _, want := range []string{
		"useradd --system --create-home --home-dir " + rt.StackHomeDir + "/mail --shell /usr/sbin/nologin --user-group herald-mail",
		// Next range after every listed one, also another user's.
		"usermod --add-subuids 365536-431071 herald-mail",
		"usermod --add-subgids 100000-165535 herald-mail",
		"loginctl enable-linger herald-mail",
		"systemctl start user@990.service",
		"systemd-run --machine=herald-mail@.host --user --wait --pipe --quiet podman secret create --replace mail.admin -\nstdin=pw",
		"podman secret create --replace mail.gen -",
		"systemctl --user -M herald-mail@ daemon-reload",
		"systemctl --user -M herald-mail@ restart mail.service",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing call %q in:\n%s", want, calls)
		}
	}
	if v, err := store.Get("mail/gen"); err != nil || len(v) != 64 {
		t.Errorf("generated secret not stored: %q, %v", v, err)
	}
	unit, err := os.ReadFile(filepath.Join(rt.QuadletUsersDir, "990", "mail.container"))
	if err != nil || !strings.Contains(string(unit), "Image=x") {
		t.Fatalf("unit not installed: %v", err)
	}
}

func TestApplyQuadlet_StopsRemovedServices(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	ctx := context.Background()
	two := map[string]string{"mail.container": "a", "mail-web.container": "b"}
	if err := rt.applyQuadlet(ctx, QuadletApply{Stack: "mail", Units: two}); err != nil {
		t.Fatal(err)
	}
	if err := rt.applyQuadlet(ctx, QuadletApply{Stack: "mail", Units: map[string]string{"mail.container": "a"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, log), "systemctl --user -M herald-mail@ stop mail-web.service") {
		t.Fatal("removed service not stopped")
	}
	if _, err := os.Stat(filepath.Join(rt.QuadletUsersDir, "990", "mail-web.container")); !os.IsNotExist(err) {
		t.Fatalf("removed unit still installed: %v", err)
	}
}

func TestApplyQuadlet_Refusals(t *testing.T) {
	fakeBin(t)
	for name, in := range map[string]QuadletApply{
		"another stack's secret": {Stack: "mail", Units: map[string]string{"mail.container": ""}, Secrets: []config.SecretRef{{Key: "budget/session", Target: "s"}}},
		"daemon key":             {Stack: "mail", Units: map[string]string{"mail.container": ""}, Secrets: []config.SecretRef{{Key: "herald/github_token", Target: "s"}}},
		"path in unit name":      {Stack: "mail", Units: map[string]string{"../mail.container": ""}},
		"foreign unit name":      {Stack: "mail", Units: map[string]string{"caddy.container": ""}},
		"kube":                   {Stack: "mail", Units: map[string]string{"mail.kube": ""}},
		"no units":               {Stack: "mail"},
		"bad target":             {Stack: "mail", Units: map[string]string{"mail.container": ""}, Secrets: []config.SecretRef{{Key: "mail/x", Target: "a/b"}}},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newRuntime(t, newStore(t))
			if err := rt.applyQuadlet(context.Background(), in); !errors.Is(err, errRefused) {
				t.Fatalf("err = %v, want refused", err)
			}
		})
	}
}

func TestPin_OnlyRootDeploysAPinnedStack(t *testing.T) {
	rt := newRuntime(t, newStore(t))
	if err := rt.setPin("anvil", true); err != nil {
		t.Fatal(err)
	}
	if err := rt.guard(callerDaemon, "anvil", noop); !errors.Is(err, errRefused) {
		t.Fatalf("daemon on pinned stack: %v", err)
	}
	if err := rt.guard(callerRoot, "anvil", noop); err != nil {
		t.Fatalf("root on pinned stack: %v", err)
	}
	if err := rt.guard(callerDaemon, "budget", noop); err != nil {
		t.Fatalf("daemon on unpinned stack: %v", err)
	}
	if err := rt.setPin("anvil", false); err != nil {
		t.Fatal(err)
	}
	if err := rt.guard(callerDaemon, "anvil", noop); err != nil {
		t.Fatalf("daemon after unpin: %v", err)
	}
}

func TestPin_RefusedForDaemonOverSocket(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	srv := &Server{Store: newStore(t), DaemonUID: os.Getuid(), Runtime: newRuntime(t, newStore(t)), Logger: discard()}
	c := serve(t, srv)
	if _, err := post[Done](t, c, OpPin, PinCall{Stack: "anvil", Pinned: false}); !errors.Is(err, sockhttp.ErrRefused) {
		t.Fatalf("err = %v, want refused", err)
	}
}

func noop() error { return nil }

// A stack named like one of herald's own units would let a deploy replace
// it: herald-helper.service runs as root.
func TestGuard_ReservedNames(t *testing.T) {
	rt := newRuntime(t, newStore(t))
	for _, name := range []string{"helper", "caddy", "herald", "herald-x"} {
		ran := false
		err := rt.guard(callerRoot, name, func() error { ran = true; return nil })
		if !errors.Is(err, errRefused) || ran {
			t.Errorf("%s: err = %v, ran = %v; want refused", name, err, ran)
		}
	}
}

// The stack user's slice is capped before its containers start.
func TestApplyQuadlet_LimitsSliceBeforeStart(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	err := rt.applyQuadlet(context.Background(), QuadletApply{
		Stack: "mail", Units: map[string]string{"mail.container": ""}, Limits: &config.Limits{Memory: "1G"},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := readLog(t, log)
	limit := strings.Index(calls, "systemctl set-property user-990.slice MemoryMax=1G MemorySwapMax=0 TasksMax=1024")
	restart := strings.Index(calls, "restart mail.service")
	if limit < 0 || limit > restart {
		t.Fatalf("want the slice limited before the restart:\n%s", calls)
	}
}
