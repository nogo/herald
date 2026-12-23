package deployer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
)

// fakeRuntime records what the helper would be asked to do.
type fakeRuntime struct {
	RootHelper // nil: a Quadlet stack calls nothing else
	prepared   []helper.QuadletApply
	applied    []helper.QuadletApply
	downed     []string
	pinned     error // the answer to MayDeploy
	missing    error // the answer to PrepareQuadlet
	err        error
}

func (f *fakeRuntime) MayDeploy(context.Context, string) error { return f.pinned }

func (f *fakeRuntime) PrepareQuadlet(_ context.Context, in helper.QuadletApply) error {
	f.prepared = append(f.prepared, in)
	return f.missing
}

func (f *fakeRuntime) ApplyQuadlet(_ context.Context, in helper.QuadletApply) error {
	f.applied = append(f.applied, in)
	return f.err
}

func (f *fakeRuntime) DownQuadlet(_ context.Context, stack string) error {
	f.downed = append(f.downed, stack)
	return f.err
}

// quadletEnv extends the pipeline sandbox with a fake Quadlet generator and a
// Quadlet stack "mail" in the server repo. The generator logs its unit dir to
// callLog and fails with a message on stderr when HERALD_TEST_GEN_FAIL=1.
type quadletEnv struct {
	*pipelineEnv
	src     string // the stack's directory in the server repo
	callLog string
	runtime *fakeRuntime
}

func newQuadletEnv(t *testing.T) *quadletEnv {
	t.Helper()
	e := &quadletEnv{pipelineEnv: newPipelineEnv(t), runtime: &fakeRuntime{}}
	tmp := t.TempDir()
	e.callLog = filepath.Join(tmp, "calls.log")
	gen := filepath.Join(tmp, "generator")
	script := `#!/bin/sh
echo "generator $* dirs=$QUADLET_UNIT_DIRS" >> ` + e.callLog + `
if [ "$HERALD_TEST_GEN_FAIL" = "1" ]; then
	echo "unsupported key 'BogusKey'" >&2
	exit 1
fi
exit 0
`
	if err := os.WriteFile(gen, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	saved := quadletGenerators
	quadletGenerators = []string{gen}
	t.Cleanup(func() { quadletGenerators = saved })

	e.src = filepath.Join(e.dataDir, "repo", "stacks", "mail")
	e.writeUnit(t, "mail.container", "[Container]\nImage=docker.io/stalwartlabs/stalwart:latest\nSecret=mail.admin,type=env,target=ADMIN\nNetwork=mail.network\n\n[Install]\nWantedBy=default.target\n")
	e.writeUnit(t, "mail.network", "[Network]\n")
	e.writeUnit(t, "README.md", "not a unit\n")
	if err := e.store.Set("mail/admin", "s3cr3t"); err != nil {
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
	d := e.pipelineEnv.deployer(map[string]config.Stack{"mail": {
		Path:    "stacks/mail",
		Runtime: config.RuntimeQuadlet,
		Secrets: []config.SecretRef{{Key: "mail/admin", Target: "admin"}},
	}})
	d.Helper = e.runtime
	return d
}

func TestDeploy_QuadletStack(t *testing.T) {
	e := newQuadletEnv(t)

	if err := deploy(e.deployer(), "mail"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	stage := filepath.Join(e.servicesDir, "mail", "next")
	if got := readFile(t, e.callLog); !strings.Contains(got, "generator -dryrun dirs="+stage) {
		t.Errorf("dry run over the stage missing: %q", got)
	}
	if len(e.runtime.applied) != 1 {
		t.Fatalf("applies = %d, want 1", len(e.runtime.applied))
	}
	got := e.runtime.applied[0]
	if got.Stack != "mail" {
		t.Errorf("stack = %q", got.Stack)
	}
	names := slices.Sorted(func(yield func(string) bool) {
		for k := range got.Units {
			if !yield(k) {
				return
			}
		}
	})
	if strings.Join(names, ",") != "mail.container,mail.network" {
		t.Errorf("units = %v; only Quadlet files go to the helper", names)
	}
	if !strings.Contains(got.Units["mail.container"], "Image=docker.io/stalwartlabs/stalwart") {
		t.Errorf("unit content not sent: %q", got.Units["mail.container"])
	}
	if len(got.Secrets) != 1 || got.Secrets[0].Key != "mail/admin" {
		t.Errorf("secrets = %+v; the helper gets references, never values", got.Secrets)
	}
	if ups := e.composeUpCalls(t); len(ups) != 0 {
		t.Errorf("compose ran for a quadlet stack: %q", ups)
	}
	if got := deployedVersion(t, filepath.Join(e.servicesDir, "mail")); got != "path@"+fakeCommit {
		t.Errorf("version = %q, want path@%s", got, fakeCommit)
	}
}

// A stack whose units fail a check never reaches the helper.
func TestDeploy_QuadletRejectedNeverReachesHelper(t *testing.T) {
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
		{"pod file", func(t *testing.T, e *quadletEnv) {
			e.writeUnit(t, "mail.pod", "[Pod]\n")
		}, "takes .container, .network and .volume files only"},
		{"helper's unit check", func(t *testing.T, e *quadletEnv) {
			e.writeUnit(t, "mail-db.container", "[Container]\nImage=x\nNetwork=mail.network\nVolume=/srv/db:/data:U\n[Install]\nWantedBy=default.target\n")
		}, `option "U" is not allowed`},
		{"generator failure", func(t *testing.T, e *quadletEnv) {
			t.Setenv("HERALD_TEST_GEN_FAIL", "1")
		}, "unsupported key 'BogusKey'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newQuadletEnv(t)
			tt.setup(t, e)
			err := deploy(e.deployer(), "mail")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Deploy error = %v, want %q", err, tt.wantErr)
			}
			if len(e.runtime.prepared)+len(e.runtime.applied) != 0 {
				t.Errorf("a rejected deploy reached the helper")
			}
		})
	}
}

func TestDeploy_QuadletWithoutHelperFails(t *testing.T) {
	e := newQuadletEnv(t)
	d := e.deployer()
	d.Helper = nil
	err := deploy(d, "mail")
	if !errors.Is(err, helper.ErrNoHelper) {
		t.Fatalf("Deploy error = %v, want ErrNoHelper", err)
	}
}

// A pin and a wrong tag both stop the deploy while the old units still run.
func TestDeploy_QuadletStoppedByTheHelperIsBlocked(t *testing.T) {
	for name, set := range map[string]func(*fakeRuntime){
		"pinned":        func(f *fakeRuntime) { f.pinned = errors.New("stack \"mail\" is pinned") },
		"image missing": func(f *fakeRuntime) { f.missing = errors.New("manifest unknown") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newQuadletEnv(t)
			set(e.runtime)
			res := e.deployer().Deploy(t.Context(), Request{Stack: "mail", Trigger: TriggerCommand})
			if res.Outcome != Blocked {
				t.Errorf("result = %+v, want blocked", res)
			}
			if len(e.runtime.applied) != 0 {
				t.Error("the units were replaced")
			}
		})
	}
}

func TestDeploy_QuadletApplyErrorIsFailed(t *testing.T) {
	e := newQuadletEnv(t)
	e.runtime.err = errors.New("the unit did not start")
	res := e.deployer().Deploy(t.Context(), Request{Stack: "mail", Trigger: TriggerCommand})
	if res.Outcome != Failed || !strings.Contains(res.Message, "did not start") {
		t.Errorf("result = %+v, want failed with the helper's error", res)
	}
	if got := deployedVersion(t, filepath.Join(e.servicesDir, "mail")); got != "" {
		t.Errorf("a failed deploy was recorded as deployed: %q", got)
	}
}

func TestDown_QuadletStack(t *testing.T) {
	e := newQuadletEnv(t)
	if err := e.deployer().Down(context.Background(), "mail", false); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if strings.Join(e.runtime.downed, ",") != "mail" {
		t.Errorf("downed = %v", e.runtime.downed)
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
	if len(e.runtime.downed) != 0 {
		t.Error("a refused down reached the helper")
	}
}
