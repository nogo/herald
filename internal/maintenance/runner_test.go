package maintenance

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	"github.com/nogo/herald/internal/secrets"
)

func discardLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(100)}))
}

// mustConfig builds a config whose stacks have the given name → repo mapping.
func mustConfig(t *testing.T, repos map[string]string) *config.Config {
	t.Helper()
	cfg := &config.Config{Stacks: map[string]config.Stack{}}
	for name, repo := range repos {
		cfg.Stacks[name] = config.Stack{Repo: repo}
	}
	return cfg
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPathStackChanged(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	for _, sub := range []string{"appA", "appB"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sub, "file"), []byte("v1"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	c1 := git(t, dir, "rev-parse", "--short", "HEAD")

	// Change appA only, commit.
	if err := os.WriteFile(filepath.Join(dir, "appA", "file"), []byte("v2"), 0644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "bump appA")

	ctx := context.Background()

	if changed, err := pathStackChanged(ctx, dir, c1, "appA"); err != nil || !changed {
		t.Errorf("appA changed since %s: got (%v, %v), want (true, nil)", c1, changed, err)
	}
	if changed, err := pathStackChanged(ctx, dir, c1, "appB"); err != nil || changed {
		t.Errorf("appB changed since %s: got (%v, %v), want (false, nil)", c1, changed, err)
	}
	// No deploy record → treat as changed (deploy once to establish the stamp).
	if changed, err := pathStackChanged(ctx, dir, "", "appB"); err != nil || !changed {
		t.Errorf("empty fromCommit: got (%v, %v), want (true, nil)", changed, err)
	}
	// Unknown commit → error surfaced (caller redeploys to be safe).
	if _, err := pathStackChanged(ctx, dir, "deadbeef", "appA"); err == nil {
		t.Error("unknown fromCommit: expected error, got nil")
	}
}

// fakeDeployer is a stackDeployer test double: it records what was requested
// and lets the test dictate the outcome, so surveyStacks' handling of deploy
// results can be tested without a real Docker host.
type fakeDeployer struct {
	deployErr error         // the result of every deploy
	hold      chan struct{} // when set, async deploys end only once it closes

	deployCalls []string
	asyncCalls  []string
}

func (f *fakeDeployer) Deploy(_ context.Context, stackName, _ string) error {
	f.deployCalls = append(f.deployCalls, stackName)
	return f.deployErr
}

func (f *fakeDeployer) DeployAsync(stackName, _ string) func(context.Context) error {
	f.asyncCalls = append(f.asyncCalls, stackName)
	return func(ctx context.Context) error {
		if f.hold != nil {
			select {
			case <-f.hold:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return f.deployErr
	}
}

// autoDeployConfig builds a config with a single auto-deploy path stack whose
// deploy directory already exists (so surveyStacks reaches the deploy branch)
// and, when drifted is true, whose recorded config fingerprint no longer
// matches the stack (so ConfigDrift starts true).
func autoDeployConfig(t *testing.T, drifted bool) (*config.Config, config.Stack, string) {
	t.Helper()
	servicesDir := t.TempDir()
	name := "app"
	stack := config.Stack{Path: "app", AutoDeploy: true}

	deployDir := filepath.Join(servicesDir, name)
	if err := os.MkdirAll(deployDir, 0755); err != nil {
		t.Fatal(err)
	}
	if drifted {
		if err := os.WriteFile(filepath.Join(deployDir, "deployed_config"), []byte("stale-hash"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := &config.Config{
		Server: config.Server{ServicesDir: servicesDir},
		Stacks: map[string]config.Stack{name: stack},
	}
	return cfg, stack, name
}

func TestSurveyStacksSyncDeploySuccess(t *testing.T) {
	cfg, _, name := autoDeployConfig(t, true)
	fd := &fakeDeployer{}
	r := &Runner{
		DataDir:  t.TempDir(),
		Logger:   discardLogger(t),
		Secrets:  secrets.NewStore(t.TempDir()),
		Deployer: fd,
	}
	rep := &Report{}
	r.surveyStacks(context.Background(), cfg, Options{RedeployChanged: true, BlockOnDeploys: true}, true, rep)

	if len(fd.deployCalls) != 1 || len(fd.asyncCalls) != 0 {
		t.Fatalf("expected one synchronous deploy call, got sync=%v async=%v", fd.deployCalls, fd.asyncCalls)
	}
	sr := rep.Stacks[0]
	if sr.Name != name || sr.Action != "redeployed" {
		t.Errorf("got Action %q, want %q", sr.Action, "redeployed")
	}
	if sr.Detail != "" {
		t.Errorf("got Detail %q, want empty on success", sr.Detail)
	}
	if sr.ConfigDrift {
		t.Error("ConfigDrift should be cleared after a confirmed successful deploy")
	}
}

func TestSurveyStacksSyncDeployFailure(t *testing.T) {
	cfg, _, _ := autoDeployConfig(t, true)
	fd := &fakeDeployer{deployErr: errors.New("compose up: boom")}
	r := &Runner{
		DataDir:  t.TempDir(),
		Logger:   discardLogger(t),
		Secrets:  secrets.NewStore(t.TempDir()),
		Deployer: fd,
	}
	rep := &Report{}
	r.surveyStacks(context.Background(), cfg, Options{RedeployChanged: true, BlockOnDeploys: true}, true, rep)

	sr := rep.Stacks[0]
	if sr.Action == "redeployed" {
		t.Error("a failed deploy must not be recorded as redeployed")
	}
	if sr.Action != "deploy failed" {
		t.Errorf("got Action %q, want %q", sr.Action, "deploy failed")
	}
	if !strings.Contains(sr.Detail, "boom") {
		t.Errorf("Detail %q does not surface the deploy error", sr.Detail)
	}
	if !sr.ConfigDrift {
		t.Error("ConfigDrift must not be cleared merely because a failed deployment was attempted")
	}
	if !rep.Failed() {
		t.Error("Report.Failed() should be true when a stack recorded a failed deploy")
	}
}

// newTestRunner returns a runner whose server repo holds cfg and a routable
// compose file for its stack "app".
func newTestRunner(t *testing.T, cfg *config.Config, fd *fakeDeployer) *Runner {
	t.Helper()
	dataDir := t.TempDir()
	app := filepath.Join(config.DataDir(dataDir).Repo(), "app")
	if err := os.MkdirAll(app, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "compose.yml"), []byte("services:\n  app:\n    expose: [\"80\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return &Runner{
		DataDir:  dataDir,
		Logger:   discardLogger(t),
		Secrets:  secrets.NewStore(t.TempDir()),
		Deployer: fd,
		Config:   config.NewLive(cfg),
		Reload:   func() (*config.Config, error) { return cfg, nil },
	}
}

// The daemon runs deploys side by side, and its pass ends with their results.
func TestRunReportsAsyncDeployResults(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantAction string
		wantStage  string
	}{
		{"success", nil, "redeployed", ""},
		{"failure", &deployer.StageError{Stage: "Compose up", Err: errors.New("boom")}, "deploy failed", "Compose up"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installFakeComposePS(t, `{"Service":"web","State":"running"}`)
			cfg, _, _ := autoDeployConfig(t, true)
			fd := &fakeDeployer{deployErr: tc.err}

			rep := newTestRunner(t, cfg, fd).Run(t.Context(), Options{RedeployChanged: true})

			if len(fd.asyncCalls) != 1 || len(fd.deployCalls) != 0 {
				t.Fatalf("expected one async deploy, got sync=%v async=%v", fd.deployCalls, fd.asyncCalls)
			}
			sr := rep.Stacks[0]
			if sr.Action != tc.wantAction || sr.Stage != tc.wantStage || sr.State != "running" {
				t.Errorf("stack report = %+v, want action %q, stage %q, state running", sr, tc.wantAction, tc.wantStage)
			}
			if sr.ConfigDrift != (tc.err != nil) {
				t.Errorf("ConfigDrift = %v after deploy error %v", sr.ConfigDrift, tc.err)
			}
			if rep.Failed() != (tc.err != nil) {
				t.Errorf("Failed() = %v after deploy error %v", rep.Failed(), tc.err)
			}
		})
	}
}

// A pass that runs out of time must not turn an unknown result into a failure
// or a success.
func TestRunTimeoutLeavesDeployQueued(t *testing.T) {
	cfg, _, _ := autoDeployConfig(t, true)
	fd := &fakeDeployer{hold: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	rep := newTestRunner(t, cfg, fd).Run(ctx, Options{RedeployChanged: true})

	if got := rep.Stacks[0].Action; got != "deploy queued" {
		t.Errorf("Action = %q, want %q", got, "deploy queued")
	}
	if got := rep.Receipt("").Outcome; got != OutcomePending {
		t.Errorf("receipt outcome = %q, want %q", got, OutcomePending)
	}
}

// A second push must not move the checkout while the first one's deploy reads
// it, so its pass waits.
func TestRunHoldsTheNextPassUntilDeploysEnd(t *testing.T) {
	cfg, _, _ := autoDeployConfig(t, true)
	fd := &fakeDeployer{hold: make(chan struct{})}
	r := newTestRunner(t, cfg, fd)
	posted := make(chan struct{}, 1)
	reloads := make(chan struct{}, 2)
	r.Reload = func() (*config.Config, error) { reloads <- struct{}{}; return cfg, nil }

	first := make(chan struct{})
	go func() { r.Run(t.Context(), Options{RedeployChanged: true}); close(first) }()
	<-reloads
	go func() { r.Run(t.Context(), Options{}); posted <- struct{}{} }()

	select {
	case <-reloads:
		t.Fatal("the second pass reloaded the config while a deploy was running")
	case <-time.After(100 * time.Millisecond):
	}
	close(fd.hold)
	<-first
	<-posted
}

// A manual stack stays manual, but a push that changes it must not look done.
func TestSurveyStacksManualStackNeedsDeploy(t *testing.T) {
	cfg, stack, name := autoDeployConfig(t, false)
	stack.AutoDeploy = false
	cfg.Stacks[name] = stack
	fd := &fakeDeployer{}
	rep := &Report{}

	// No git repo behind the runner: the change check fails, which counts as changed.
	newTestRunner(t, cfg, fd).surveyStacks(t.Context(), cfg, Options{RedeployChanged: true}, true, rep)

	if len(fd.asyncCalls)+len(fd.deployCalls) != 0 {
		t.Fatalf("a stack without auto_deploy was deployed: %+v", fd)
	}
	if sr := rep.Stacks[0]; sr.Action != "needs deploy" || !sr.Changed {
		t.Errorf("stack report = %+v, want a changed stack that needs a deploy", sr)
	}
}

func TestSameRepoSet(t *testing.T) {
	desired := []string{"a", "b"}
	cases := []struct {
		name  string
		known map[string]int64
		want  bool
	}{
		{"equal", map[string]int64{"a": 1, "b": 2}, true},
		{"missing", map[string]int64{"a": 1}, false},
		{"extra (repo removed from config)", map[string]int64{"a": 1, "b": 2, "c": 3}, false},
		{"different repo", map[string]int64{"a": 1, "x": 2}, false},
	}
	for _, tc := range cases {
		if got := sameRepoSet(tc.known, desired); got != tc.want {
			t.Errorf("%s: sameRepoSet = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// installFakeComposePS puts a fake docker on PATH whose `compose ps` prints out.
func installFakeComposePS(t *testing.T, out string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\ncat <<'JSON'\n" + out + "\nJSON\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A crash-looping service shows up in `compose ps` as "restarting". The pass
// must judge it the way `herald status` does, not call the stack running.
func TestSurveyStacksReportsCrashLoopAsDegraded(t *testing.T) {
	installFakeComposePS(t, `{"Service":"web","State":"running"}
{"Service":"worker","State":"restarting"}`)
	cfg, _, _ := autoDeployConfig(t, false)
	r := &Runner{
		DataDir:  t.TempDir(),
		Logger:   discardLogger(t),
		Secrets:  secrets.NewStore(t.TempDir()),
		Deployer: &fakeDeployer{},
	}
	rep := &Report{}

	r.surveyStacks(context.Background(), cfg, Options{}, true, rep)

	if got := rep.Stacks[0].State; got != "degraded" {
		t.Errorf("State = %q, want %q", got, "degraded")
	}
}

func TestRunWarnsMissingDNSToken(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{Server: config.Server{ServicesDir: dir, TLS: &config.TLSConfig{DNS: "hetzner"}}}
	r := &Runner{Config: config.NewLive(cfg), Reload: func() (*config.Config, error) { return cfg, nil }, DataDir: dir, Secrets: secrets.NewStore(dir), Logger: discardLogger(t)}
	rep := r.Run(context.Background(), Options{})
	var out strings.Builder
	rep.Render(&out)
	if !strings.Contains(out.String(), "DNS-01 is inactive") || !strings.Contains(out.String(), "herald/hetzner_token") {
		t.Fatalf("missing DNS warning: %s", out.String())
	}
	if rep.Failed() {
		t.Fatal("missing DNS token blocked deployment")
	}
}

func TestEnsureCaddy_ReappliesDNSSetupWhileRunning(t *testing.T) {
	cases := []struct {
		name    string
		tls     *config.TLSConfig
		want    string
		applied bool
	}{
		{"stock Caddy is applied once, then left alone", nil, "running", false},
		{"DNS-01 is re-applied", &config.TLSConfig{DNS: "hetzner"}, "started", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			applied := filepath.Join(dir, "applied")
			script := "#!/bin/sh\ncase \"$1\" in\n ps) echo abc123 ;;\n compose) touch " + applied + " ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

			r := &Runner{Logger: discardLogger(t), HeraldPort: 9483, Secrets: secrets.NewStore(dir)}
			cfg := &config.Config{Server: config.Server{ServicesDir: dir, DeployDomain: "herald.example.com", TLS: tc.tls}, Stacks: map[string]config.Stack{"app": {Path: "stacks/app", Domain: "app.example.com"}}}
			if tc.tls == nil {
				// First pass writes the compose file; the case under test is the next one.
				r.ensureCaddy(context.Background(), cfg)
				_ = os.Remove(applied)
			}
			if got := r.ensureCaddy(context.Background(), cfg); got != tc.want {
				t.Errorf("ensureCaddy = %q, want %q", got, tc.want)
			}
			if _, err := os.Stat(applied); (err == nil) != tc.applied {
				t.Errorf("compose up ran = %v, want %v", err == nil, tc.applied)
			}
		})
	}
}

// A route added or removed changes the rendered compose file; a running Caddy
// must be re-applied for the label change to take effect.
func TestEnsureCaddy_ReappliesWhenRoutesChange(t *testing.T) {
	dir := t.TempDir()
	applied := filepath.Join(dir, "applied")
	script := "#!/bin/sh\ncase \"$1\" in\n ps) echo abc123 ;;\n compose) touch " + applied + " ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	r := &Runner{Logger: discardLogger(t), HeraldPort: 9483, Secrets: secrets.NewStore(dir)}
	cfg := &config.Config{Server: config.Server{ServicesDir: dir, DeployDomain: "herald.example.com"}, Stacks: map[string]config.Stack{"app": {Path: "stacks/app", Domain: "app.example.com"}}}
	ctx := context.Background()

	steps := []struct {
		name    string
		routes  map[string]config.Route
		want    string
		applied bool
	}{
		{"first pass", nil, "started", true},
		{"unchanged", nil, "running", false},
		{"route added", map[string]config.Route{"sidenote": {Domain: "note.example.com", Upstream: "192.168.42.12:7300"}}, "started", true},
		{"route unchanged", map[string]config.Route{"sidenote": {Domain: "note.example.com", Upstream: "192.168.42.12:7300"}}, "running", false},
		{"route removed", nil, "started", true},
	}
	for _, s := range steps {
		_ = os.Remove(applied)
		cfg.Routes = s.routes
		if got := r.ensureCaddy(ctx, cfg); got != s.want {
			t.Errorf("%s: ensureCaddy = %q, want %q", s.name, got, s.want)
		}
		if _, err := os.Stat(applied); (err == nil) != s.applied {
			t.Errorf("%s: compose up ran = %v, want %v", s.name, err == nil, s.applied)
		}
	}
}

// A server where nothing has a domain needs no proxy: ensureCaddy neither
// starts Caddy nor touches docker, so a Podman-only server passes maintenance.
func TestEnsureCaddy_NotNeededWithoutDomains(t *testing.T) {
	dir := t.TempDir()
	called := filepath.Join(dir, "called")
	script := "#!/bin/sh\ntouch " + called + "\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	r := &Runner{Logger: discardLogger(t), HeraldPort: 9483, Secrets: secrets.NewStore(dir)}
	cfg := &config.Config{
		Server: config.Server{ServicesDir: dir},
		Stacks: map[string]config.Stack{"stalwart": {Path: "stacks/stalwart", Runtime: config.RuntimeQuadlet}},
	}
	if got := r.ensureCaddy(context.Background(), cfg); got != "not needed" {
		t.Errorf("ensureCaddy = %q, want %q", got, "not needed")
	}
	if _, err := os.Stat(called); err == nil {
		t.Error("docker ran although no proxy is needed")
	}
}

// A repo stack pinned to a tag is released by a server-repo commit that changes
// the pin. auto_deploy decides whether that deploys it, as for every stack.
func TestSurveyStacksRepoStackRedeploysOnNewTag(t *testing.T) {
	for _, tc := range []struct {
		name       string
		autoDeploy bool
		wantAction string
	}{
		{"auto_deploy", true, "deploy queued"},
		{"manual", false, "needs deploy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, name := autoDeployConfig(t, false)
			stack := config.Stack{Repo: "acme/app", Tag: "v1", AutoDeploy: tc.autoDeploy}
			stamp := filepath.Join(deployer.StackInstance(cfg, name).Dir, "deployed_config")
			if err := os.WriteFile(stamp, []byte(stack.Hash()), 0644); err != nil {
				t.Fatal(err)
			}
			survey := func() StackReport {
				cfg.Stacks[name] = stack
				rep := &Report{}
				newTestRunner(t, cfg, &fakeDeployer{}).surveyStacks(t.Context(), cfg, Options{RedeployChanged: true}, true, rep)
				return rep.Stacks[0]
			}

			if got := survey().Action; got != "none" {
				t.Errorf("unchanged pin: Action = %q, want none", got)
			}
			stack.Tag = "v2"
			if got := survey().Action; got != tc.wantAction {
				t.Errorf("new pin: Action = %q, want %q", got, tc.wantAction)
			}
		})
	}
}

// A native stack lives in config.yml alone: a new release pin is config
// drift, and an auto_deploy native stack redeploys on it; without drift it
// stays as it is.
func TestSurveyStacksNativeRedeploysOnNewPin(t *testing.T) {
	for _, drifted := range []bool{true, false} {
		cfg, _, name := autoDeployConfig(t, drifted)
		stack := config.Stack{Runtime: config.RuntimeNative, AutoDeploy: true,
			Native: &config.NativeConfig{URL: "https://example.com/x", SHA256: strings.Repeat("a", 64)}}
		cfg.Stacks[name] = stack
		if !drifted {
			inst := deployer.StackInstance(cfg, name)
			if err := os.WriteFile(filepath.Join(inst.Dir, "deployed_config"), []byte(stack.Hash()), 0644); err != nil {
				t.Fatal(err)
			}
		}
		fd := &fakeDeployer{}
		r := &Runner{DataDir: t.TempDir(), Logger: discardLogger(t), Secrets: secrets.NewStore(t.TempDir()), Deployer: fd}
		rep := &Report{}
		r.surveyStacks(context.Background(), cfg, Options{RedeployChanged: true, BlockOnDeploys: true}, true, rep)
		if got := len(fd.deployCalls); got != map[bool]int{true: 1, false: 0}[drifted] {
			t.Errorf("drifted=%v: deploys = %d", drifted, got)
		}
		if rep.Stacks[0].Source != "native" {
			t.Errorf("source = %q, want native", rep.Stacks[0].Source)
		}
	}
}
