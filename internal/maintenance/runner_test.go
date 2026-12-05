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
	deployErr   error
	asyncQueued bool

	deployCalls []string
	asyncCalls  []string
}

func (f *fakeDeployer) Deploy(_ context.Context, stackName, _ string) error {
	f.deployCalls = append(f.deployCalls, stackName)
	return f.deployErr
}

func (f *fakeDeployer) DeployAsync(stackName, _ string) bool {
	f.asyncCalls = append(f.asyncCalls, stackName)
	return f.asyncQueued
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

func TestSurveyStacksAsyncSubmission(t *testing.T) {
	cfg, _, _ := autoDeployConfig(t, true)
	fd := &fakeDeployer{asyncQueued: true}
	r := &Runner{
		DataDir:  t.TempDir(),
		Logger:   discardLogger(t),
		Secrets:  secrets.NewStore(t.TempDir()),
		Deployer: fd,
	}
	rep := &Report{}
	// BlockOnDeploys is false: the daemon path, which dispatches and moves on.
	r.surveyStacks(context.Background(), cfg, Options{RedeployChanged: true}, true, rep)

	if len(fd.asyncCalls) != 1 || len(fd.deployCalls) != 0 {
		t.Fatalf("expected one async submission, got sync=%v async=%v", fd.deployCalls, fd.asyncCalls)
	}
	sr := rep.Stacks[0]
	if sr.Action == "redeployed" {
		t.Error("an async submission must never be reported as completed")
	}
	if sr.Action != "deploy queued" {
		t.Errorf("got Action %q, want %q", sr.Action, "deploy queued")
	}
	if !sr.ConfigDrift {
		t.Error("ConfigDrift must stay set until the async result is known")
	}
	if rep.Failed() {
		t.Error("a queued submission is not a failure")
	}
}

func TestSurveyStacksAsyncDropped(t *testing.T) {
	cfg, _, _ := autoDeployConfig(t, false)
	fd := &fakeDeployer{asyncQueued: false}
	r := &Runner{
		DataDir:  t.TempDir(),
		Logger:   discardLogger(t),
		Secrets:  secrets.NewStore(t.TempDir()),
		Deployer: fd,
	}
	rep := &Report{}
	r.surveyStacks(context.Background(), cfg, Options{RedeployChanged: true}, true, rep)

	sr := rep.Stacks[0]
	if sr.Action != "deploy dropped" {
		t.Errorf("got Action %q, want %q", sr.Action, "deploy dropped")
	}
	if sr.Detail == "" {
		t.Error("a dropped submission should explain why in Detail")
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

func TestCommitOutcome(t *testing.T) {
	long := strings.Repeat("x", 300)
	cases := []struct {
		name      string
		rep       Report
		wantState string
		wantDesc  string
	}{
		{"rejected config names paths relative to the repo",
			Report{Config: ConfigResult{Error: "stack \"shop\": compose file /data/repo/shop/compose.yml has\nseveral services"}},
			"failure", `config rejected, nothing deployed: stack "shop": compose file shop/compose.yml has several services`},
		{"failed deploy",
			Report{Config: ConfigResult{Loaded: true}, Stacks: []StackReport{{Name: "wiki", Action: "none"}, {Name: "shop", Action: "deploy failed", Detail: "image not found"}}},
			"failure", `stack "shop": deploy failed: image not found`},
		{"applied with queued deploys",
			Report{Config: ConfigResult{Loaded: true}, Stacks: []StackReport{{Action: "deploy queued"}, {Action: "redeployed"}, {Action: "none"}}},
			"success", "config applied, 2 stack(s) redeploying"},
		{"applied without deploys", Report{Config: ConfigResult{Loaded: true}}, "success", "config applied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, desc := tc.rep.CommitOutcome("/data/repo")
			if state != tc.wantState || desc != tc.wantDesc {
				t.Errorf("CommitOutcome = %q, %q; want %q, %q", state, desc, tc.wantState, tc.wantDesc)
			}
		})
	}

	_, desc := (&Report{Config: ConfigResult{Error: long}}).CommitOutcome("/data/repo")
	if n := len([]rune(desc)); n != 140 || !strings.HasSuffix(desc, "…") {
		t.Errorf("long description: %d runes, ends %q; want 140 ending in …", n, desc[len(desc)-5:])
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
