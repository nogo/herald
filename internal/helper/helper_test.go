package helper

import (
	"context"
	"errors"
	"fmt"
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
	bin := t.TempDir()
	script := "#!/bin/sh\ncase $1 in\nencrypt) printf CRED:; base64 -w0;;\ndecrypt) sed s/^CRED:// \"$2\" | base64 -d;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "systemd-creds"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return secrets.NewStore(t.TempDir())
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

// The worker never touches the store. With Docker it is root-equivalent and
// may resolve what a Compose stack needs, still without changing anything.
func TestPolicy_WorkerOverSocket(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root: the caller is root")
	}
	store := newStore(t)
	if err := store.Set(t.Context(), "budget/session", "s3cret"); err != nil {
		t.Fatal(err)
	}
	docker := false
	c := serve(t, &Server{Store: store, WorkerUID: os.Getuid(), WorkerHasDocker: func() bool { return docker }, Logger: discard()})
	resolve := SecretsCall{Stack: "budget", Secrets: config.Secrets{"session": "manual"}}

	if _, err := post[SecretValues](t, c, OpSecretsResolve, resolve); !errors.Is(err, sockhttp.ErrRefused) {
		t.Errorf("resolve without Docker: %v, want refused", err)
	}
	docker = true
	out, err := post[SecretValues](t, c, OpSecretsResolve, resolve)
	if err != nil || out.Env["session"] != "s3cret" {
		t.Errorf("resolve with Docker: %v, %v", out.Env, err)
	}
	for _, outside := range []SecretsCall{
		{Stack: "budget", Secrets: config.Secrets{"../../etc/shadow": "manual"}},
		{Stack: "../etc", Secrets: config.Secrets{"shadow": "manual"}},
	} {
		if out, err := post[SecretValues](t, c, OpSecretsResolve, outside); !errors.Is(err, sockhttp.ErrRefused) {
			t.Errorf("%v: %v, %v, want refused", outside, out, err)
		}
	}
	if err := store.Set(t.Context(), "budget/session", "a\nADMIN=1"); err != nil {
		t.Fatal(err)
	}
	if out, err := post[SecretValues](t, c, OpSecretsResolve, resolve); err == nil {
		t.Errorf("a value of several lines became an environment variable: %v", out)
	}
}

func TestPolicy_UnknownCallerRefused(t *testing.T) {
	srv := &Server{Store: newStore(t), WorkerUID: os.Getuid() + 1, Logger: discard()}
	c := serve(t, srv)
	if os.Getuid() == 0 {
		t.Skip("running as root: the caller is root")
	}
	_, err := post[SecretValues](t, c, OpSecretsResolve, SecretsCall{})
	if !errors.Is(err, sockhttp.ErrRefused) {
		t.Fatalf("err = %v, want refused", err)
	}
}

// running makes a fake systemctl report that every service stays up.
const running = "case \"$*\" in *ActiveState*) echo ActiveState=active; echo NRestarts=0;; esac\n"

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
		if name == "systemctl" {
			script += running
		}
		if name == "podman" {
			script += "case \"$*\" in 'network ls'*) echo '[]';; esac\n"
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
	if err := store.Set(t.Context(), "mail/admin", "pw"); err != nil {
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
		Secrets: config.Secrets{"admin": "manual", "gen": "hex"},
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
	if v, err := store.Get(t.Context(), "mail/gen"); err != nil || len(v) != 64 {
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
		"another stack's secret": {Stack: "mail", Units: map[string]string{"mail.container": container}, Secrets: config.Secrets{"../budget/session": "manual"}},
		"unknown secret kind":    {Stack: "mail", Units: map[string]string{"mail.container": container}, Secrets: config.Secrets{"S": "rot13"}},
		"path in unit name":      {Stack: "mail", Units: map[string]string{"../mail.container": container}},
		"foreign unit name":      {Stack: "mail", Units: map[string]string{"caddy.container": container}},
		"kube":                   {Stack: "mail", Units: map[string]string{"mail.kube": ""}},
		"pod":                    {Stack: "mail", Units: map[string]string{"mail.pod": "[Pod]\n"}},
		"build":                  {Stack: "mail", Units: map[string]string{"mail.build": "[Build]\n"}},
		"no units":               {Stack: "mail"},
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
func TestApplyQuadlet_RefusesServiceAnotherFileGenerates(t *testing.T) {
	for name, tc := range map[string]struct{ stack, unit, other string }{
		"same file name":         {"mail", "mail-db.container", "mail-db.container"},
		"container of a stack":   {"mail", "mail.network", "herald/mail-network/mail-network.container"},
		"network of a stack":     {"mail-network", "mail-network.container", "herald/mail/mail.network"},
		"kube file":              {"mail", "mail.container", "mail.kube"},
		"another stack's volume": {"mail-data-volume", "mail-data-volume.container", "herald/mail/mail-data.volume"},
	} {
		t.Run(name, func(t *testing.T) {
			log := fakeBin(t)
			rt := newRuntime(t, newStore(t))
			other := filepath.Join(filepath.Dir(rt.QuadletDir), tc.other)
			if err := writeFileAtomic(other, []byte(container), 0644); err != nil {
				t.Fatal(err)
			}
			units := map[string]string{tc.unit: container, tc.stack + "-app.container": container}
			if filepath.Ext(tc.unit) == ".network" {
				units[tc.unit] = "[Network]\n"
			}
			err := rt.applyQuadlet(t.Context(), QuadletApply{Stack: tc.stack, Units: units})
			if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), tc.unit) || !strings.Contains(err.Error(), other) {
				t.Fatalf("err = %v, want refused with %s and %s", err, tc.unit, other)
			}
			if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "useradd") {
				t.Error("a refused deploy created a user")
			}
		})
	}
}

// A similar name is no clash, and neither is what the stack itself has installed.
func TestApplyQuadlet_AcceptsItsOwnAndOtherServices(t *testing.T) {
	fakeBin(t)
	rt := newRuntime(t, newStore(t))
	if err := writeFileAtomic(filepath.Join(rt.QuadletDir, "mail-network", "mail-network-db.container"), []byte(container), 0644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: map[string]string{"mail.container": container, "mail.network": "[Network]\n"}}); err != nil {
			t.Fatal(err)
		}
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
	if err := rt.guard(t.Context(), callerWorker, "anvil", noop); !errors.Is(err, errRefused) {
		t.Fatalf("worker on pinned stack: %v", err)
	}
	if err := rt.guard(t.Context(), callerRoot, "anvil", noop); err != nil {
		t.Fatalf("root on pinned stack: %v", err)
	}
	if err := rt.guard(t.Context(), callerWorker, "budget", noop); err != nil {
		t.Fatalf("worker on unpinned stack: %v", err)
	}
	if err := rt.setPin("anvil", false); err != nil {
		t.Fatal(err)
	}
	if err := rt.guard(t.Context(), callerWorker, "anvil", noop); err != nil {
		t.Fatalf("worker after unpin: %v", err)
	}
}

// A pin for a typing error or a Compose stack protects nothing. The operator
// hears about it from the command.
func TestInstalled(t *testing.T) {
	rt := newRuntime(t, newStore(t))
	rt.UnitDir = t.TempDir()
	for name, path := range map[string]string{
		"quadlet": filepath.Join(rt.QuadletDir, "quadlet", "quadlet.container"),
		"native":  filepath.Join(rt.UnitDir, "herald-native.service"),
		"podman":  filepath.Join(filepath.Dir(rt.PinFile), "images", "podman.env"),
	} {
		if rt.installed(name) {
			t.Errorf("%s counts as installed before its deploy", name)
		}
		if err := writeFileAtomic(path, nil, 0644); err != nil {
			t.Fatal(err)
		}
		if !rt.installed(name) {
			t.Errorf("%s does not count as installed", name)
		}
	}
}

func TestPin_RefusedForWorkerOverSocket(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	srv := &Server{Store: newStore(t), WorkerUID: os.Getuid(), Runtime: newRuntime(t, newStore(t)), Logger: discard()}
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
	for _, name := range []string{"helper", "caddy", "herald", "herald-x", "events"} {
		ran := false
		err := rt.guard(t.Context(), callerRoot, name, func() error { ran = true; return nil })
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
		Stack: "mail-x", Units: map[string]string{"mail-x.container": container},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := readLog(t, log)
	limit := strings.Index(calls, `systemctl set-property herald-mail\x2dx.slice MemoryMax=2G MemorySwapMax=0 TasksMax=1024`)
	restart := strings.Index(calls, "restart mail-x.service")
	if limit < 0 || limit > restart {
		t.Fatalf("want the slice limited before the restart:\n%s", calls)
	}
}

// A deploy that cannot start must say why, and must not hand the worker an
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
	c := (&Client{http: serve(t, &Server{Store: rt.Store, WorkerUID: os.Getuid(), Runtime: rt, Logger: discard()})})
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

	if err := rt.setPin("mail", true); err != nil {
		t.Fatal(err)
	}
	if err := prepare("here"); !errors.Is(err, sockhttp.ErrRefused) {
		t.Errorf("prepare of a pinned stack: %v, want refused", err)
	}
}

// systemctl restart succeeds as soon as the process exists. A deploy must not
// report success for an app that then crashes or that systemd restarts.
func TestApplyQuadlet_CrashAfterStartFails(t *testing.T) {
	for name, state := range map[string]string{
		"waiting for a restart":  "ActiveState=activating\nNRestarts=0",
		"up between two crashes": "ActiveState=active\nNRestarts=2",
		"gave up":                "ActiveState=failed\nNRestarts=5",
	} {
		t.Run(name, func(t *testing.T) {
			log := fakeBin(t)
			script := "#!/bin/sh\ncase \"$*\" in *ActiveState*) printf '" + state + "\n';; esac\n"
			if err := os.WriteFile(filepath.Join(filepath.Dir(log), "systemctl"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			err := newRuntime(t, newStore(t)).applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: map[string]string{"mail.container": container}})
			if err == nil || !strings.Contains(err.Error(), "stopped after its start") {
				t.Fatalf("err = %v, want the crash reported", err)
			}
		})
	}
}

// A worker that gives up on a slow stack asks for the next one right away. The
// helper must drop the old work then, or the next call waits for its lock.
func TestHelper_DropsTheWorkOfACallerThatGaveUp(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root: the caller is root")
	}
	log := fakeBin(t)
	bin := filepath.Dir(log)
	for name, script := range map[string]string{
		"systemctl": "#!/bin/sh\ncase \"$*\" in *'restart slow.service') exec sleep 60;; esac\n" + running,
		"podman":    "#!/bin/sh\ncase \"$*\" in 'image exists'*) exit 1;; *slow-image*) exec sleep 60;; esac\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	rt := newRuntime(t, newStore(t))
	c := &Client{http: serve(t, &Server{Store: rt.Store, WorkerUID: os.Getuid(), Runtime: rt, Logger: discard()})}
	slow := QuadletApply{Stack: "slow", Units: map[string]string{"slow.container": strings.Replace(container, "Image=x", "Image=slow-image", 1)}}
	for name, call := range map[string]func(context.Context, QuadletApply) error{"prepare": c.PrepareQuadlet, "apply": c.ApplyQuadlet} {
		t.Run(name, func(t *testing.T) {
			short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			if err := call(short, slow); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("slow call: %v", err)
			}
			next, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			if err := c.ApplyQuadlet(next, QuadletApply{Stack: "mail", Units: map[string]string{"mail.container": container}}); err != nil {
				t.Fatalf("the next stack still waits: %v", err)
			}
		})
	}
}

// A release of the app changes one unit of the stack. Its database runs on.
func TestApplyQuadlet_RestartsOnlyWhatChanged(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	apply := func(tag string, fresh bool) string {
		t.Helper()
		if err := os.WriteFile(log, nil, 0644); err != nil {
			t.Fatal(err)
		}
		units := map[string]string{"mail.container": strings.Replace(container, "Image=x", "Image=x:"+tag, 1), "mail-db.container": container}
		if err := rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: units, Fresh: fresh}); err != nil {
			t.Fatal(err)
		}
		return readLog(t, log)
	}
	const both, app = "systemctl restart mail-db.service mail.service\n", "systemctl restart mail.service\n"
	if calls := apply("one", false); !strings.Contains(calls, both) {
		t.Errorf("first deploy:\n%s", calls)
	}
	if calls := apply("two", false); !strings.Contains(calls, app) || strings.Contains(calls, "restart mail-db") {
		t.Errorf("app release:\n%s", calls)
	}
	if calls := apply("two", true); !strings.Contains(calls, both) {
		t.Errorf("deploy by the operator:\n%s", calls)
	}
	// A retry after a crash has the same units, and must not report success.
	crashed := "#!/bin/sh\necho \"systemctl $*\" >> " + log + "\ncase \"$*\" in *ActiveState*) echo ActiveState=activating; echo NRestarts=3;; esac\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(log), "systemctl"), []byte(crashed), 0755); err != nil {
		t.Fatal(err)
	}
	units := map[string]string{"mail.container": strings.Replace(container, "Image=x", "Image=x:two", 1), "mail-db.container": container}
	if err := rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: units}); err == nil {
		t.Error("a crashed container with an unchanged unit counts as deployed")
	}
}

// systemd keeps the number of restarts until the next manual start.
func TestApplyQuadlet_RecoveredCrash(t *testing.T) {
	for name, tc := range map[string]struct {
		state    string
		up       time.Duration
		restarts bool
	}{
		"crashed once, long ago": {"active", 24 * time.Hour, false},
		"up between two crashes": {"active", 5 * time.Second, true},
		"waits for a restart":    {"activating", 24 * time.Hour, true},
	} {
		t.Run(name, func(t *testing.T) {
			log := fakeBin(t)
			rt := newRuntime(t, newStore(t))
			apply := func(tag string) error {
				units := map[string]string{"mail.container": strings.Replace(container, "Image=x", "Image=x:"+tag, 1), "mail-db.container": container}
				return rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: units})
			}
			if err := apply("one"); err != nil {
				t.Fatal(err)
			}
			// The database keeps its count, whatever the release does.
			script := fmt.Sprintf("#!/bin/sh\necho \"systemctl $*\" >> %s\ncase \"$*\" in *ActiveState*mail-db.service) echo ActiveState=%s; echo NRestarts=1; echo ActiveEnterTimestamp=@%d; exit;; esac\n%s",
				log, tc.state, time.Now().Add(-tc.up).Unix(), running)
			if err := os.WriteFile(filepath.Join(filepath.Dir(log), "systemctl"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(log, nil, 0644); err != nil {
				t.Fatal(err)
			}
			if err := apply("two"); (err != nil) != tc.restarts {
				t.Errorf("release: %v, want a failure: %t", err, tc.restarts)
			}
			if got := strings.Contains(readLog(t, log), "restart mail-db.service"); got != tc.restarts {
				t.Errorf("restarted the database: %t, want %t:\n%s", got, tc.restarts, readLog(t, log))
			}
		})
	}
}

// Every app release has its own image tag. The one that a release replaces goes.
func TestApplyQuadlet_RemovesReplacedImage(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	for _, tag := range []string{"one", "two", "two"} {
		unit := strings.Replace(container, "Image=x", "Image=x:"+tag, 1)
		if err := rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: map[string]string{"mail.container": unit}}); err != nil {
			t.Fatal(err)
		}
	}
	calls := readLog(t, log)
	if strings.Count(calls, "podman image rm x:one") != 1 || strings.Contains(calls, "image rm x:two") {
		t.Fatalf("want only the replaced image removed:\n%s", calls)
	}
}

func TestApplyQuadlet_RetriesAfterFailedReload(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	apply := func(tag string) error {
		units := map[string]string{"mail.container": strings.Replace(container, "Image=x", "Image=x:"+tag, 1), "mail-db.container": container}
		return rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Units: units})
	}
	if err := apply("one"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(log), "systemctl")
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(script, []byte("if [ \"$1\" = daemon-reload ] && [ -n \"$FAIL_RELOAD\" ]; then exit 1; fi\n")...), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAIL_RELOAD", "1")
	if err := apply("two"); err == nil {
		t.Fatal("reload succeeded")
	}
	t.Setenv("FAIL_RELOAD", "")
	if err := os.WriteFile(log, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := apply("two"); err != nil {
		t.Fatal(err)
	}
	if calls := readLog(t, log); !strings.Contains(calls, "systemctl restart mail.service\n") || strings.Contains(calls, "restart mail-db") {
		t.Errorf("retry must restart only the app:\n%s", calls)
	}
}
