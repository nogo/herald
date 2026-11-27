package deployer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
)

const quadletSecret = "s3cr3t-value-never-in-argv"

// quadletEnv extends the pipeline sandbox with fake systemctl, systemd-run and
// Quadlet generator binaries, and a Quadlet stack "mail" in the IaC repo.
//
// Every fake appends "<name> <args>" to callLog. systemd-run appends its stdin
// to stdinLog. `systemctl --user show` prints HERALD_TEST_LOADSTATE (default
// "loaded") once per service. The generator logs QUADLET_UNIT_DIRS and exits 1
// with a message on stderr when HERALD_TEST_GEN_FAIL=1.
type quadletEnv struct {
	*pipelineEnv
	src      string // the stack's directory in the IaC repo
	root     string // QuadletRoot under the test's XDG_CONFIG_HOME
	callLog  string
	stdinLog string
}

func newQuadletEnv(t *testing.T) *quadletEnv {
	t.Helper()
	e := &quadletEnv{pipelineEnv: newPipelineEnv(t)}
	tmp := t.TempDir()
	e.callLog = filepath.Join(tmp, "calls.log")
	e.stdinLog = filepath.Join(tmp, "stdin.log")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	e.root = filepath.Join(tmp, "config", "containers", "systemd", "herald")

	bin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{
		"systemctl": `#!/bin/sh
echo "systemctl $*" >> ` + e.callLog + `
case " $* " in
*" show "*)
	shift 5
	for s in "$@"; do echo "${HERALD_TEST_LOADSTATE:-loaded}"; done
	;;
esac
exit 0
`,
		"systemd-run": `#!/bin/sh
echo "systemd-run $*" >> ` + e.callLog + `
cat >> ` + e.stdinLog + `
echo >> ` + e.stdinLog + `
exit 0
`,
		"generator": `#!/bin/sh
echo "generator $* dirs=$QUADLET_UNIT_DIRS" >> ` + e.callLog + `
if [ "$HERALD_TEST_GEN_FAIL" = "1" ]; then
	echo "unsupported key 'BogusKey'" >&2
	exit 1
fi
exit 0
`,
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	saved := quadletGenerators
	quadletGenerators = []string{filepath.Join(bin, "generator")}
	t.Cleanup(func() { quadletGenerators = saved })

	e.src = filepath.Join(e.dataDir, "repo", "stacks", "mail")
	e.writeUnit(t, "mail.container", "[Container]\nImage=docker.io/stalwartlabs/stalwart:latest\nSecret=mail.admin,type=env,target=ADMIN\n\n[Install]\nWantedBy=default.target\n")
	e.writeUnit(t, "mail.network", "[Network]\n")
	e.writeUnit(t, "README.md", "not a unit\n")
	if err := e.store.Set("mail/admin", quadletSecret); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *quadletEnv) writeUnit(t *testing.T, file, content string) {
	t.Helper()
	if err := os.MkdirAll(e.src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.src, file), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func (e *quadletEnv) deployer() *Deployer {
	return e.pipelineEnv.deployer(map[string]config.Stack{"mail": {
		Path:    "stacks/mail",
		Runtime: config.RuntimeQuadlet,
		Secrets: []config.SecretRef{{Key: "mail/admin", Target: "admin"}},
	}})
}

func (e *quadletEnv) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(e.callLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (e *quadletEnv) restarted(t *testing.T) bool {
	for _, c := range e.calls(t) {
		if strings.HasPrefix(c, "systemctl --user restart") {
			return true
		}
	}
	return false
}

func TestDeploy_QuadletStack(t *testing.T) {
	e := newQuadletEnv(t)

	if err := e.deployer().Deploy(context.Background(), "mail", ""); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	stage := filepath.Join(e.servicesDir, "mail", "quadlet")
	want := []string{
		"generator -user -dryrun dirs=" + stage,
		"systemd-run --user --wait --pipe --quiet podman secret create --replace mail.admin -",
		"systemctl --user daemon-reload",
		"systemctl --user show -p LoadState --value mail.service mail-network.service",
		"systemctl --user restart mail.service",
	}
	if got := e.calls(t); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, f := range []string{"mail.container", "mail.network"} {
		if _, err := os.Stat(filepath.Join(e.root, "mail", f)); err != nil {
			t.Errorf("installed %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.root, "mail", "README.md")); !os.IsNotExist(err) {
		t.Errorf("README.md was installed (err %v); only Quadlet files belong there", err)
	}
	if ups := e.composeUpCalls(t); len(ups) != 0 {
		t.Errorf("compose ran for a quadlet stack: %q", ups)
	}
	if got := (Instance{Dir: filepath.Join(e.servicesDir, "mail")}).DeployedIaCCommit(); got != fakeCommit {
		t.Errorf("DeployedIaCCommit = %q, want %q", got, fakeCommit)
	}
	services, err := QuadletServices("mail")
	if err != nil || strings.Join(services, ",") != "mail.service" {
		t.Errorf("QuadletServices = %q, %v; want [mail.service]", services, err)
	}
}

// The secret reaches podman on stdin and never on a command line, where any
// local user could read it in ps or /proc.
func TestDeploy_QuadletSecretOnlyOnStdin(t *testing.T) {
	e := newQuadletEnv(t)

	if err := e.deployer().Deploy(context.Background(), "mail", ""); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	for _, c := range e.calls(t) {
		if strings.Contains(c, quadletSecret) {
			t.Errorf("secret value in argv: %q", c)
		}
	}
	if stdin := readFile(t, e.stdinLog); !strings.Contains(stdin, quadletSecret) {
		t.Errorf("secret value not on systemd-run stdin: %q", stdin)
	}
}

// A stack whose units fail a check keeps its installed units and is not
// restarted: every check runs before the install.
func TestDeploy_QuadletRejectedLeavesInstalledUnits(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, e *quadletEnv)
		wantErr string
	}{
		{"foreign file name", func(t *testing.T, e *quadletEnv) {
			e.writeUnit(t, "postgres.container", "[Container]\nImage=x\n[Install]\nWantedBy=default.target\n")
		}, "name it mail.container or mail-<name>.container"},
		{"missing Install", func(t *testing.T, e *quadletEnv) {
			e.writeUnit(t, "mail-db.container", "[Container]\nImage=x\n")
		}, "add [Install] WantedBy=default.target"},
		{"ServiceName", func(t *testing.T, e *quadletEnv) {
			e.writeUnit(t, "mail-db.container", "[Container]\nImage=x\nServiceName=db\n[Install]\nWantedBy=default.target\n")
		}, "ServiceName= is not supported"},
		{"generator failure", func(t *testing.T, e *quadletEnv) {
			t.Setenv("HERALD_TEST_GEN_FAIL", "1")
		}, "unsupported key 'BogusKey'"},
		// Stacks "mail" and "mail-web" may both ship mail-web.container.
		{"unit of another stack", func(t *testing.T, e *quadletEnv) {
			e.writeUnit(t, "mail-web.container", "[Container]\nImage=x\n[Install]\nWantedBy=default.target\n")
			writeTestFile(t, filepath.Join(e.root, "mail-web", "mail-web.container"), "[Container]\nImage=y\n")
		}, "generates mail-web.service, which"},
		// A hand-written unit the stack is meant to replace.
		{"hand-written unit", func(t *testing.T, e *quadletEnv) {
			writeTestFile(t, filepath.Join(filepath.Dir(e.root), "mail.container"), "[Container]\nImage=y\n")
		}, "generates mail.service, which"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newQuadletEnv(t)
			installed := filepath.Join(e.root, "mail")
			if err := os.MkdirAll(installed, 0755); err != nil {
				t.Fatal(err)
			}
			const previous = "[Container]\nImage=old\n[Install]\nWantedBy=default.target\n"
			if err := os.WriteFile(filepath.Join(installed, "mail.container"), []byte(previous), 0644); err != nil {
				t.Fatal(err)
			}
			tt.setup(t, e)

			err := e.deployer().Deploy(context.Background(), "mail", "")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Deploy error = %v, want %q", err, tt.wantErr)
			}
			if got := readFile(t, filepath.Join(installed, "mail.container")); got != previous {
				t.Errorf("installed unit changed:\n%s", got)
			}
			if e.restarted(t) {
				t.Errorf("a rejected deploy restarted units: %q", e.calls(t))
			}
		})
	}
}

func TestDeploy_QuadletNotGeneratedFails(t *testing.T) {
	e := newQuadletEnv(t)
	t.Setenv("HERALD_TEST_LOADSTATE", "not-found")

	err := e.deployer().Deploy(context.Background(), "mail", "")
	if err == nil || !strings.Contains(err.Error(), "quadlet did not generate mail.service") {
		t.Fatalf("Deploy error = %v, want a not-generated failure", err)
	}
	if e.restarted(t) {
		t.Errorf("restarted a unit Quadlet did not generate: %q", e.calls(t))
	}
}

// A unit dropped from the stack is stopped before its file goes away; after
// the swap nothing would stop it.
func TestDeploy_QuadletStopsRemovedUnit(t *testing.T) {
	e := newQuadletEnv(t)
	installed := filepath.Join(e.root, "mail")
	if err := os.MkdirAll(installed, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installed, "mail-old.container"), []byte("[Container]\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := e.deployer().Deploy(context.Background(), "mail", ""); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	calls := strings.Join(e.calls(t), "\n")
	stop := strings.Index(calls, "systemctl --user stop mail-old.service")
	reload := strings.Index(calls, "systemctl --user daemon-reload")
	if stop < 0 || reload < 0 || stop > reload {
		t.Errorf("want mail-old.service stopped before daemon-reload, calls:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(installed, "mail-old.container")); !os.IsNotExist(err) {
		t.Errorf("removed unit still installed (err %v)", err)
	}
}

func TestDown_QuadletStack(t *testing.T) {
	e := newQuadletEnv(t)
	d := e.deployer()
	if err := d.Deploy(context.Background(), "mail", ""); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if err := os.Remove(e.callLog); err != nil {
		t.Fatal(err)
	}

	if err := d.Down(context.Background(), "mail", false); err != nil {
		t.Fatalf("Down: %v", err)
	}

	want := "systemctl --user stop mail.service\nsystemctl --user daemon-reload"
	if got := strings.Join(e.calls(t), "\n"); got != want {
		t.Errorf("calls =\n%s\nwant\n%s", got, want)
	}
	if _, err := os.Stat(filepath.Join(e.root, "mail")); !os.IsNotExist(err) {
		t.Errorf("units still installed after Down (err %v)", err)
	}
	if calls := e.dockerCalls(t); len(calls) != 0 {
		t.Errorf("Down ran docker for a quadlet stack: %q", calls)
	}
}

func TestDown_QuadletRefusesVolumes(t *testing.T) {
	e := newQuadletEnv(t)

	err := e.deployer().Down(context.Background(), "mail", true)
	if err == nil || !strings.Contains(err.Error(), "podman volume rm") {
		t.Fatalf("Down error = %v, want a refusal naming podman volume rm", err)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
