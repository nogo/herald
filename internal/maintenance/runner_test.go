package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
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

// fakeDeployer is a stackDeployer test double: it records the requests and lets
// the test dictate the outcome, so that a sync can be tested without Docker.
type fakeDeployer struct {
	result deployer.Result // of every deploy; the stack is filled in
	hold   chan struct{}   // when set, deploys end only once it closes

	requests []deployer.Request
}

func (f *fakeDeployer) DeployAsync(req deployer.Request) func(context.Context) deployer.Result {
	f.requests = append(f.requests, req)
	return func(ctx context.Context) deployer.Result {
		if f.hold != nil {
			select {
			case <-f.hold:
			case <-ctx.Done():
				return deployer.Result{Stack: req.Stack, Outcome: deployer.Deploying}
			}
		}
		res := f.result
		res.Stack = req.Stack
		return res
	}
}

func (f *fakeDeployer) stacks() string {
	var names []string
	for _, r := range f.requests {
		names = append(names, r.Stack)
	}
	return strings.Join(names, ",")
}

// writeRecord gives a stack the record of an approved deploy with entry.
func writeRecord(t *testing.T, cfg *config.Config, name string, rec deployer.Record) {
	t.Helper()
	dir := deployer.StackInstance(cfg, name).Dir
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "record.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// autoDeployConfig builds a config with one auto_deploy path stack, "app", whose
// entry changed since its last deploy.
func autoDeployConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := &config.Config{
		Server: config.Server{ServicesDir: t.TempDir()},
		Stacks: map[string]config.Stack{"app": {Path: "app", AutoDeploy: true}},
	}
	writeRecord(t, cfg, "app", deployer.Record{Approved: time.Now(),
		Deployed: &deployer.DeployedRecord{Version: "path@old", Entry: &config.Stack{Path: "elsewhere"}}})
	return cfg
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

func TestRunReportsDeployResults(t *testing.T) {
	cfg := autoDeployConfig(t)
	fd := &fakeDeployer{result: deployer.Result{Outcome: deployer.Failed, Step: "Compose up", State: "stopped", Message: "boom"}}

	rep := newTestRunner(t, cfg, fd).Run(t.Context(), Options{Trigger: deployer.TriggerServerPush})

	if len(fd.requests) != 1 || fd.requests[0].Trigger != deployer.TriggerServerPush {
		t.Fatalf("requests = %+v", fd.requests)
	}
	if res := rep.Stacks[0].Result; res == nil || res.Step != "Compose up" || res.Stack != "app" {
		t.Errorf("result = %+v", res)
	}
	if rc := rep.Receipt(""); rc.Outcome != OutcomeFailure || rc.Message != "app: failed at Compose up, now stopped: boom" {
		t.Errorf("receipt = %+v", rc)
	}
}

// A sync hands over what is new, changed or broken, and leaves the rest alone.
func TestRunDeploysOnlyWhatDiffers(t *testing.T) {
	native := func(sum string) config.Stack {
		return config.Stack{Runtime: config.RuntimeNative, Native: &config.NativeConfig{URL: "https://example.com/x", SHA256: sum}}
	}
	app := func(tag string) config.Stack { return config.Stack{Repo: "acme/app", Tag: tag} }
	cfg := &config.Config{
		Server: config.Server{ServicesDir: t.TempDir()},
		Stacks: map[string]config.Stack{
			"new": app("v1"), "same": app("v1"), "tagged": app("v2"), "pinned": native("b"),
			"down": app("v1"), "downchanged": app("v2"), "broken": app("v1"),
		},
		InvalidStacks: map[string]error{"broken": errors.New("x"), "brokennew": errors.New("y")},
	}
	for name, entry := range map[string]config.Stack{
		"same": app("v1"), "tagged": app("v1"), "pinned": native("a"), "down": app("v1"), "downchanged": app("v1"), "broken": app("v1"),
	} {
		rec := deployer.Record{Approved: time.Now(), Deployed: &deployer.DeployedRecord{Version: "x@1", Entry: &entry}}
		if strings.HasPrefix(name, "down") {
			rec.Approved = time.Time{}
		}
		writeRecord(t, cfg, name, rec)
	}
	fd := &fakeDeployer{result: deployer.Result{Outcome: deployer.NeedsDeploy}}

	rep := newTestRunner(t, cfg, fd).Run(t.Context(), Options{Trigger: deployer.TriggerServerPush})

	if got, want := fd.stacks(), "broken,brokennew,downchanged,new,pinned,tagged"; got != want {
		t.Errorf("deploys = %s, want %s", got, want)
	}
	if len(rep.Stacks) != 8 {
		t.Errorf("report holds %d stacks, want all 8", len(rep.Stacks))
	}
}

// A route has no record, so its last working version is what the previous sync
// remembered.
func TestRunRemembersRoutesAndReportsBrokenOnes(t *testing.T) {
	good := config.Route{Domain: "nas.example.com", Upstream: "192.168.1.4:80"}
	cfg := &config.Config{
		Server:        config.Server{ServicesDir: t.TempDir()},
		Routes:        map[string]config.Route{"nas": good},
		InvalidRoutes: map[string]error{"nas": errors.New(`route "nas": domain is required`)},
	}
	installFakeDocker(t, "abc123") // Caddy's container
	r := newTestRunner(t, cfg, &fakeDeployer{})
	rc := r.Run(t.Context(), Options{}).Receipt("")
	if rc.Outcome != OutcomeFailure || len(rc.Routes) != 1 || !strings.Contains(rc.Message, "domain is required") {
		t.Errorf("receipt = %+v, want a failure that names the route", rc)
	}
	if got, ok := config.DataDir(r.DataDir).RunningRoute("nas"); !ok || got != good {
		t.Errorf("remembered route = %+v, %v", got, ok)
	}
}

// A sync that runs out of time must not turn an unknown result into a failure
// or a success.
func TestRunTimeoutLeavesDeployPending(t *testing.T) {
	fd := &fakeDeployer{hold: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	rep := newTestRunner(t, autoDeployConfig(t), fd).Run(ctx, Options{})

	if got := rep.Stacks[0].Result.Outcome; got != deployer.Deploying {
		t.Errorf("outcome = %q, want deploying", got)
	}
	if got := rep.Receipt("").Outcome; got != OutcomePending {
		t.Errorf("receipt outcome = %q, want %q", got, OutcomePending)
	}
}

// A second push must not move the checkout while the first one's deploy reads
// it, so its sync waits.
func TestRunHoldsTheNextSyncUntilDeploysEnd(t *testing.T) {
	cfg := autoDeployConfig(t)
	fd := &fakeDeployer{hold: make(chan struct{})}
	r := newTestRunner(t, cfg, fd)
	reloads := make(chan struct{}, 2)
	r.Reload = func() (*config.Config, error) { reloads <- struct{}{}; return cfg, nil }

	first, second := make(chan struct{}), make(chan struct{})
	go func() { r.Run(t.Context(), Options{}); close(first) }()
	<-reloads
	go func() { r.Run(t.Context(), Options{}); close(second) }()

	select {
	case <-reloads:
		t.Fatal("the second sync read the config while a deploy was running")
	case <-time.After(100 * time.Millisecond):
	}
	close(fd.hold)
	<-first
	<-second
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

// installFakeDocker puts a fake docker on PATH that prints out, whatever it is
// asked.
func installFakeDocker(t *testing.T, out string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\ncat <<'JSON'\n" + out + "\nJSON\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRunWarnsMissingDNSToken(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{Server: config.Server{ServicesDir: dir, TLS: &config.TLSConfig{DNS: "hetzner"}}}
	r := &Runner{Config: config.NewLive(cfg), Reload: func() (*config.Config, error) { return cfg, nil }, DataDir: dir, Secrets: secrets.NewStore(dir), Logger: discardLogger(t)}
	rep := r.Run(context.Background(), Options{})
	if !strings.Contains(rep.DNSWarning, "DNS-01 is inactive") || !strings.Contains(rep.DNSWarning, "herald/hetzner_token") {
		t.Fatalf("missing DNS warning: %q", rep.DNSWarning)
	}
	if rc := rep.Receipt(""); rc.Outcome != OutcomeSuccess {
		t.Fatalf("missing DNS token failed the sync: %+v", rc)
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
