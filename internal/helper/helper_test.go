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
// systemd-run, nft and podman) to the returned file and succeed.
func fakeBin(t *testing.T, failing ...string) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	for _, name := range []string{"useradd", "usermod", "loginctl", "systemctl", "systemd-run", "nft", "podman"} {
		script := "#!/bin/sh\necho \"" + name + " $*\" >> " + log + "\n"
		if name == "systemd-run" || name == "nft" || name == "podman" {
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
	created := false
	return &Runtime{
		QuadletDir: filepath.Join(dir, "systemd", "herald"),
		PinFile:    filepath.Join(dir, "pinned"),
		EgressFile: filepath.Join(dir, "egress.json"),
		ResolvConf: filepath.Join(dir, "resolv.conf"),
		Store:      store,
		Logger:     discard(),
		lookupUser: func(name string) (*user.User, error) {
			// The first lookup misses, so the helper creates the user.
			if !created {
				created = true
				return nil, user.UnknownUserError(name)
			}
			return &user.User{Username: name, Uid: "990", Gid: "991"}, nil
		},
	}
}

// container is a minimal .container file the helper accepts.
const container = "[Container]\nImage=x\nNetwork=none\n[Install]\nWantedBy=default.target\n"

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
			"mail.container":   "[Container]\nImage=x\nNetwork=mail.network\nVolume=mail-data.volume:/data\nSecret=mail.admin,type=env,target=ADMIN\n[Install]\nWantedBy=default.target\n",
			"mail.network":     "[Network]\n",
			"mail-data.volume": "[Volume]\n",
		},
		Secrets: []config.SecretRef{{Key: "mail/admin", Target: "admin"}, {Key: "mail/gen", Target: "gen", Generate: "hex"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := readLog(t, log)
	for _, want := range []string{
		"useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin --user-group herald-mail",
		"podman secret create --replace mail.admin -\nstdin=pw",
		"podman secret create --replace mail.gen -",
		"systemctl daemon-reload",
		"systemctl reset-failed mail.service\nsystemctl restart mail.service",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing call %q in:\n%s", want, calls)
		}
	}
	for _, gone := range []string{"usermod", "loginctl", "systemd-run", "systemctl --user"} {
		if strings.Contains(calls, gone) {
			t.Errorf("rootful deploy still calls %q:\n%s", gone, calls)
		}
	}
	if v, err := store.Get("mail/gen"); err != nil || len(v) != 64 {
		t.Errorf("generated secret not stored: %q, %v", v, err)
	}
	dir := filepath.Join(rt.QuadletDir, "mail")
	unit := readLog(t, filepath.Join(dir, "mail.container"))
	for _, want := range []string{"Image=x\n", "User=990\n", "Group=991\n", "UserNS=host\n", "DropCapability=all\n", "NoNewPrivileges=true\n", "Slice=herald-mail.slice\n", "RestrictNamespaces=~user\n"} {
		if !strings.Contains(unit, want) {
			t.Errorf("installed unit lacks %q:\n%s", want, unit)
		}
	}
	if vol := readLog(t, filepath.Join(dir, "mail-data.volume")); !strings.Contains(vol, "User=990\nGroup=991\n") {
		t.Errorf("volume not owned by the stack user:\n%s", vol)
	}
	if net := readLog(t, filepath.Join(dir, "mail.network")); !strings.Contains(net, "PodmanArgs=--interface-name="+bridgeName("mail", "mail.network")) {
		t.Errorf("network bridge not named:\n%s", net)
	}
}

func TestApplyQuadlet_StopsRemovedServices(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	ctx := context.Background()
	two := map[string]string{"mail.container": container, "mail-web.container": container}
	if err := rt.applyQuadlet(ctx, QuadletApply{Stack: "mail", Units: two}); err != nil {
		t.Fatal(err)
	}
	if err := rt.applyQuadlet(ctx, QuadletApply{Stack: "mail", Units: map[string]string{"mail.container": container}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, log), "systemctl stop mail-web.service") {
		t.Fatal("removed service not stopped")
	}
	if _, err := os.Stat(filepath.Join(rt.QuadletDir, "mail", "mail-web.container")); !os.IsNotExist(err) {
		t.Fatalf("removed unit still installed: %v", err)
	}
}

func TestApplyQuadlet_Refusals(t *testing.T) {
	fakeBin(t)
	for name, in := range map[string]QuadletApply{
		"another stack's secret": {Stack: "mail", Units: map[string]string{"mail.container": container}, Secrets: []config.SecretRef{{Key: "budget/session", Target: "s"}}},
		"daemon key":             {Stack: "mail", Units: map[string]string{"mail.container": container}, Secrets: []config.SecretRef{{Key: "herald/github_token", Target: "s"}}},
		"path in unit name":      {Stack: "mail", Units: map[string]string{"../mail.container": container}},
		"foreign unit name":      {Stack: "mail", Units: map[string]string{"caddy.container": container}},
		"kube":                   {Stack: "mail", Units: map[string]string{"mail.kube": ""}},
		"pod":                    {Stack: "mail", Units: map[string]string{"mail.pod": "[Pod]\n"}},
		"build":                  {Stack: "mail", Units: map[string]string{"mail.build": "[Build]\n"}},
		"no units":               {Stack: "mail"},
		"bad target":             {Stack: "mail", Units: map[string]string{"mail.container": container}, Secrets: []config.SecretRef{{Key: "mail/x", Target: "a/b"}}},
	} {
		t.Run(name, func(t *testing.T) {
			rt := newRuntime(t, newStore(t))
			if err := rt.applyQuadlet(context.Background(), in); !errors.Is(err, errRefused) {
				t.Fatalf("err = %v, want refused", err)
			}
		})
	}
}

// Units of every stack and the operator's own Quadlet files share one
// namespace of system services.
func TestApplyQuadlet_RefusesNameAnotherFileHas(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	other := filepath.Join(filepath.Dir(rt.QuadletDir), "mail-db.container")
	if err := os.MkdirAll(filepath.Dir(other), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte(container), 0644); err != nil {
		t.Fatal(err)
	}
	err := rt.applyQuadlet(context.Background(), QuadletApply{Stack: "mail", Units: map[string]string{"mail-db.container": container}})
	if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v, want refused for the existing file", err)
	}
	if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "useradd") {
		t.Error("a refused deploy created a user")
	}
}

// A generated service would override a system unit from /usr/lib.
func TestApplyQuadlet_RefusesNameOfSystemUnit(t *testing.T) {
	log := fakeBin(t)
	script := "#!/bin/sh\ncase \"$*\" in *FragmentPath*sshd.service) echo /usr/lib/systemd/system/sshd.service;; esac\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(log), "systemctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	rt := newRuntime(t, newStore(t))
	err := rt.applyQuadlet(context.Background(), QuadletApply{Stack: "sshd", Units: map[string]string{"sshd.container": container}})
	if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "/usr/lib/systemd/system/sshd.service") {
		t.Fatalf("err = %v, want refused for the system unit", err)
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
	_, err := post[Done](t, c, OpPin, PinCall{Stack: "anvil", Pinned: false})
	if !errors.Is(err, sockhttp.ErrRefused) {
		t.Fatalf("err = %v, want refused", err)
	}
	// The client marks a 403 as refused; the reason must not say it twice.
	if n := strings.Count(err.Error(), "refused"); n != 1 {
		t.Errorf("err = %q says refused %d times, want once", err, n)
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

// The stack's slice is capped before its containers start. The slice name
// escapes the dash, so stack mail's limits do not nest over stack mail-x.
func TestApplyQuadlet_LimitsSliceBeforeStart(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	err := rt.applyQuadlet(context.Background(), QuadletApply{
		Stack: "mail-x", Units: map[string]string{"mail-x.container": container}, Limits: &config.Limits{Memory: "1G"},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := readLog(t, log)
	limit := strings.Index(calls, `systemctl set-property herald-mail\x2dx.slice MemoryMax=1G MemorySwapMax=0 TasksMax=1024`)
	restart := strings.Index(calls, "restart mail-x.service")
	if limit < 0 || limit > restart {
		t.Fatalf("want the slice limited before the restart:\n%s", calls)
	}
}

// A deploy that cannot start must say why, and must not hand the daemon an
// app's output: it may hold the stack's secrets.
func TestApplyQuadlet_FailedStartNamesPodmansError(t *testing.T) {
	for _, tc := range []struct {
		name, journal, want string
	}{
		{"podman's error", "Error: an older attempt\nTrying to pull docker.io/x/mail:9...\nError: unable to copy from source docker://x/mail:9: not found\n", "Error: unable to copy from source docker://x/mail:9: not found"},
		{"only app output", "password=hunter2\n", "sudo journalctl -u mail.service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := fakeBin(t)
			bin := filepath.Dir(log)
			for name, script := range map[string]string{
				"systemctl":  "#!/bin/sh\n[ \"$1\" != restart ]\n",
				"journalctl": "#!/bin/sh\ncase \"$*\" in *_COMM=podman*_SYSTEMD_UNIT=mail.service*) cat <<'J'\n" + tc.journal + "J\n;; esac\n",
			} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}
			rt := newRuntime(t, newStore(t))
			units := map[string]string{"mail.container": "[Container]\nImage=x/mail:9\nNetwork=none\n[Install]\nWantedBy=default.target\n"}

			err := rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: units})

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
			for _, unwanted := range []string{"hunter2", "older attempt"} {
				if err != nil && strings.Contains(err.Error(), unwanted) {
					t.Errorf("error = %v, want no %q in it", err, unwanted)
				}
			}
		})
	}
}

// Prepare finds a wrong tag while the old units run, and asks the registry only
// for an image that is not here.
func TestPrepareQuadlet(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root: the pin does not apply")
	}
	log := fakeBin(t)
	bin := filepath.Dir(log)
	podman := "#!/bin/sh\necho \"podman $*\" >> " + log + "\ncase \"$*\" in 'image exists here') exit 0 ;; 'image exists '*) exit 1 ;; *wrong*) echo 'manifest unknown' >&2; exit 1 ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(podman), 0755); err != nil {
		t.Fatal(err)
	}
	rt := newRuntime(t, newStore(t))
	c := NewClient(serve(t, &Server{Store: rt.Store, DaemonUID: os.Getuid(), Runtime: rt, Logger: discard()}))
	prepare := func(image string) error {
		unit := strings.Replace(container, "Image=x", "Image="+image, 1)
		return c.PrepareQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: map[string]string{"mail.container": unit}})
	}

	if err := prepare("here"); err != nil {
		t.Fatal(err)
	}
	if err := prepare("missing"); err != nil {
		t.Fatal(err)
	}
	if err := prepare("wrong"); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Errorf("err = %v, want podman's own error", err)
	}
	calls := readLog(t, log)
	if strings.Contains(calls, "pull --quiet here") || !strings.Contains(calls, "pull --quiet missing") {
		t.Errorf("pulls:\n%s", calls)
	}
	if strings.Contains(calls, "restart") || strings.Contains(calls, "daemon-reload") {
		t.Errorf("prepare touched the running units:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(rt.QuadletDir, "mail")); !os.IsNotExist(err) {
		t.Errorf("prepare installed units: %v", err)
	}

	if err := c.MayDeploy(t.Context(), "mail"); err != nil {
		t.Errorf("unpinned: %v", err)
	}
	if err := rt.setPin("mail", true); err != nil {
		t.Fatal(err)
	}
	if err := c.MayDeploy(t.Context(), "mail"); !errors.Is(err, sockhttp.ErrRefused) {
		t.Errorf("pinned: %v, want refused", err)
	}
	if err := prepare("here"); !errors.Is(err, sockhttp.ErrRefused) {
		t.Errorf("prepare of a pinned stack: %v, want refused", err)
	}
}
