package deployer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/secrets"
)

// fakeCommit is what the fake git prints for `rev-parse --short HEAD`.
const fakeCommit = "abc1234"

// pipelineEnv is a deploy sandbox: a data dir with an initialised secrets store,
// a services dir, and fake docker/git binaries on PATH that log every call.
type pipelineEnv struct {
	dataDir     string
	servicesDir string
	dockerLog   string
	store       *secrets.Store
}

func newPipelineEnv(t *testing.T) *pipelineEnv {
	t.Helper()
	root := t.TempDir()
	e := &pipelineEnv{
		dataDir:     filepath.Join(root, "data"),
		servicesDir: filepath.Join(root, "deploy"),
		dockerLog:   filepath.Join(root, "docker.log"),
	}
	if err := os.MkdirAll(e.dataDir, 0700); err != nil {
		t.Fatal(err)
	}
	e.store = secrets.NewStore(e.dataDir)
	if err := e.store.Init(); err != nil {
		t.Fatal(err)
	}
	installPipelineFakes(t, e.dockerLog)
	return e
}

// installPipelineFakes puts fake docker and git binaries at the front of PATH.
//
// docker appends its arguments to logPath, one call per line. A call containing
// " config " prints HERALD_TEST_COMPOSE_CONFIG, or an empty compose model when
// that is unset. A call containing " up " fails when HERALD_TEST_DOCKER_FAIL_UP=1, and blocks until the file named
// by HERALD_TEST_DOCKER_GATE exists when that variable is set.
//
// git creates a one-service compose.yml on clone and reset, prints fakeCommit for
// rev-parse, and succeeds for everything else.
func installPipelineFakes(t *testing.T, logPath string) {
	t.Helper()
	bin := t.TempDir()
	docker := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
case " $* " in
*" config "*)
	if [ -n "$HERALD_TEST_COMPOSE_CONFIG" ]; then
		echo "$HERALD_TEST_COMPOSE_CONFIG"
	else
		echo '{"services":{}}'
	fi
	;;
*" image inspect "*) case "$*" in *missing*) exit 1 ;; esac ;;
*" up "*)
	if [ "$HERALD_TEST_DOCKER_FAIL_UP" = "1" ]; then
		echo fake compose up failure >&2
		exit 1
	fi
	if [ -n "$HERALD_TEST_DOCKER_GATE" ]; then
		while [ ! -f "$HERALD_TEST_DOCKER_GATE" ]; do sleep 0.02; done
	fi
	;;
esac
exit 0
`, logPath)
	git := `#!/bin/sh
mode=""
last=""
for a in "$@"; do
	case "$a" in
	clone) mode=clone ;;
	rev-parse) mode=rev-parse ;;
	reset) mode=reset ;;
	esac
	last="$a"
done
case "$mode" in
clone)
	mkdir -p "$last/.git"
	printf 'services:\n  web:\n    image: example/web\n    expose: ["3000"]\n' > "$last/compose.yml"
	;;
reset) printf 'services:\n  web:\n    image: example/web\n    expose: ["3000"]\n' > compose.yml ;;
rev-parse) echo ` + fakeCommit + ` ;;
esac
exit 0
`
	for name, script := range map[string]string{"docker": docker, "git": git} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func (e *pipelineEnv) deployer(stacks map[string]config.Stack) *Deployer {
	return &Deployer{
		Config: config.NewLive(&config.Config{
			Server: config.Server{ServicesDir: e.servicesDir},
			Stacks: stacks,
		}),
		Secrets: e.store,
		Logger:  discardLogger(),
		DataDir: e.dataDir,
	}
}

// dockerCalls returns the logged docker invocations, one per element.
func (e *pipelineEnv) dockerCalls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(e.dockerLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (e *pipelineEnv) composeUpCalls(t *testing.T) []string {
	t.Helper()
	var ups []string
	for _, c := range e.dockerCalls(t) {
		if strings.Contains(" "+c+" ", " up ") {
			ups = append(ups, c)
		}
	}
	return ups
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// deploy runs a deploy the way a person does and returns its error.
func deploy(d *Deployer, name string) error {
	return d.Deploy(context.Background(), Request{Stack: name, Trigger: TriggerCommand}).Err
}

func record(t *testing.T, dir string) *Record {
	t.Helper()
	rec, err := Instance{Dir: dir}.Record()
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// deployedVersion is the version of the last deploy that worked, or "".
func deployedVersion(t *testing.T, dir string) string {
	t.Helper()
	if rec := record(t, dir); rec.Deployed != nil {
		return rec.Deployed.Version
	}
	return ""
}

func repoStack() config.Stack {
	return config.Stack{
		Repo:    "acme/app",
		Branch:  "main",
		Compose: "compose.yml",
		Domain:  "app.example.com",
		Secrets: []config.SecretRef{
			{Key: "app/db_password", Type: "env", Target: "DB_PASSWORD"},
			{Key: "app/api_key", Type: "docker-secret", Target: "api_key"},
		},
	}
}

func TestDeploy_RepoStack(t *testing.T) {
	e := newPipelineEnv(t)
	if err := e.store.Set("app/db_password", "hunter2"); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Set("app/api_key", "k-123"); err != nil {
		t.Fatal(err)
	}
	stack := repoStack()
	d := e.deployer(map[string]config.Stack{"app": stack})

	if err := deploy(d, "app"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	dir := filepath.Join(e.servicesDir, "app")
	if env := readFile(t, filepath.Join(dir, ".env")); !strings.Contains(env, "DB_PASSWORD=\"hunter2\"") {
		t.Errorf(".env missing resolved env secret:\n%s", env)
	}
	if got := readFile(t, filepath.Join(dir, "secrets", "api_key")); got != "k-123" {
		t.Errorf("docker secret file = %q, want %q", got, "k-123")
	}
	override := readFile(t, filepath.Join(dir, "compose.override.yml"))
	for _, want := range []string{"caddy: app.example.com", "{{upstreams 3000}}", "herald-app-internal"} {
		if !strings.Contains(override, want) {
			t.Errorf("override missing %q:\n%s", want, override)
		}
	}

	wantUp := fmt.Sprintf("compose --project-name herald-app --env-file %s -f %s -f %s --progress plain up -d --remove-orphans",
		filepath.Join(dir, ".env"), filepath.Join(dir, "repo", "compose.yml"), filepath.Join(dir, "compose.override.yml"))
	if ups := e.composeUpCalls(t); len(ups) != 1 || ups[0] != wantUp {
		t.Errorf("compose up calls = %q, want [%q]", ups, wantUp)
	}

	if got := deployedVersion(t, dir); got != "main@"+fakeCommit {
		t.Errorf("version = %q, want %q", got, "main@"+fakeCommit)
	}
	if got, err := Compare(t.Context(), "", stack, record(t, dir)); got != Same || err != nil {
		t.Errorf("right after a deploy the stack is %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "next")); !os.IsNotExist(err) {
		t.Errorf("the checked copy, which holds secrets, is still there: %v", err)
	}
}

// A compose file from an app repo that reaches the host stops the deploy before
// compose up. The check renders the app's file without Herald's override, so
// host access granted in config.yml is not refused.
func TestDeploy_RefusesHostAccessFromAppRepo(t *testing.T) {
	e := newPipelineEnv(t)
	t.Setenv("HERALD_TEST_COMPOSE_CONFIG", `{"services":{"web":{"privileged":true}}}`)
	d := e.deployer(map[string]config.Stack{"app": {Repo: "acme/app", Branch: "main", Compose: "compose.yml", Domain: "app.example.com"}})

	err := deploy(d, "app")
	if err == nil || !strings.Contains(err.Error(), "service web: privileged") {
		t.Fatalf("Deploy error = %v, want a host access refusal", err)
	}
	if ups := e.composeUpCalls(t); len(ups) != 0 {
		t.Errorf("compose up ran after the refusal: %q", ups)
	}
	log := readFile(t, e.dockerLog)
	if !strings.Contains(log, " config --format json --no-env-resolution") {
		t.Fatalf("no compose config call in docker log:\n%s", log)
	}
	if strings.Contains(log, "compose.override.yml config") {
		t.Errorf("compose config included the override:\n%s", log)
	}
}

// Compose itself would also ask a registry for every :latest image, which fails
// for one that was built on this server.
func TestDeploy_PullsOnlyMissingImages(t *testing.T) {
	e := newPipelineEnv(t)
	t.Setenv("HERALD_TEST_COMPOSE_CONFIG", `{"services":{
		"local":{"image":"built-here:latest"}, "new":{"image":"missing:2"}, "fresh":{"image":"x","pull_policy":"always"},
		"built":{"image":"missing:1","build":{"context":"."}}}}`)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	var pulls []string
	for _, c := range e.dockerCalls(t) {
		if _, services, ok := strings.Cut(c, " pull "); ok {
			pulls = append(pulls, services)
		}
	}
	if len(pulls) != 1 || pulls[0] != "fresh new" {
		t.Errorf("pulled %q, want fresh and new", pulls)
	}

	t.Setenv("HERALD_TEST_COMPOSE_CONFIG", `{"services":{"web":{"image":"missing:2","pull_policy":"never"}}}`)
	if res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerCommand}); res.Outcome != Blocked {
		t.Errorf("result = %+v, want blocked: the image can never arrive", res)
	}
}

func TestDeploy_RefOverridesBranch(t *testing.T) {
	e := newPipelineEnv(t)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})

	if err := d.Deploy(context.Background(), Request{Stack: "app", Trigger: TriggerCommand, Ref: "refs/tags/v1.2.0"}).Err; err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	got := deployedVersion(t, filepath.Join(e.servicesDir, "app"))
	if want := "refs/tags/v1.2.0@" + fakeCommit; got != want {
		t.Errorf("version = %q, want %q", got, want)
	}
}

func TestDeploy_PathStack(t *testing.T) {
	e := newPipelineEnv(t)
	src := filepath.Join(e.dataDir, "repo", "stacks", "wiki")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "compose.yml"), []byte("services:\n  wiki:\n    image: example/wiki\n    expose: [\"80\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	d := e.deployer(map[string]config.Stack{"wiki": {Path: "stacks/wiki", Domain: "wiki.example.com"}})

	if err := deploy(d, "wiki"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	dir := filepath.Join(e.servicesDir, "wiki")
	if link, err := os.Readlink(filepath.Join(dir, "repo")); err != nil || link != src {
		t.Errorf("repo symlink = %q (%v), want %q", link, err, src)
	}
	if override := readFile(t, filepath.Join(dir, "compose.override.yml")); !strings.Contains(override, "{{upstreams 80}}") {
		t.Errorf("path stack override should default to port 80:\n%s", override)
	}
	if ups := e.composeUpCalls(t); len(ups) != 1 || !strings.Contains(ups[0], "--project-name herald-wiki ") {
		t.Errorf("compose up calls = %q, want one for herald-wiki", ups)
	}
	if got := deployedVersion(t, dir); got != "path@"+fakeCommit {
		t.Errorf("version = %q, want path@%s", got, fakeCommit)
	}
}

func TestDeploy_MissingSecretIsBlocked(t *testing.T) {
	e := newPipelineEnv(t)
	d := e.deployer(map[string]config.Stack{"app": repoStack()})

	res := d.Deploy(context.Background(), Request{Stack: "app", Trigger: TriggerCommand})
	if res.Outcome != Blocked || !strings.Contains(res.Message, "app/db_password") {
		t.Fatalf("result = %+v, want blocked, naming the missing secret", res)
	}
	if calls := e.dockerCalls(t); len(calls) != 0 {
		t.Errorf("docker called although a secret is missing: %q", calls)
	}
	// The person approved the stack, not this version.
	rec := record(t, filepath.Join(e.servicesDir, "app"))
	if rec.Approved.IsZero() || rec.Attempt.Outcome != Blocked || rec.Deployed != nil {
		t.Errorf("record = %+v", rec)
	}
}

func TestDeploy_ComposeUpFailureIsRecordedAsFailed(t *testing.T) {
	e := newPipelineEnv(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL_UP", "1")
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})

	if err := deploy(d, "app"); err == nil {
		t.Fatal("Deploy succeeded although compose up failed")
	}

	rec := record(t, filepath.Join(e.servicesDir, "app"))
	if rec.Deployed != nil || rec.Attempt.Outcome != Failed || rec.Attempt.Step != "Compose up" ||
		!strings.Contains(rec.Attempt.Message, "fake compose up failure") || rec.Attempt.Ended.IsZero() {
		t.Errorf("record = %+v, attempt %+v", rec, rec.Attempt)
	}
}

func TestDeploy_UnknownStack(t *testing.T) {
	e := newPipelineEnv(t)
	d := e.deployer(map[string]config.Stack{})

	if err := deploy(d, "ghost"); err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("Deploy error = %v, want one naming the stack", err)
	}
}

func TestDeployAsync_WaitingDeployTakesTheNewestRef(t *testing.T) {
	e := newPipelineEnv(t)
	gate := filepath.Join(t.TempDir(), "gate")
	t.Setenv("HERALD_TEST_DOCKER_GATE", gate)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})

	// The first deploy holds at compose up until the gate opens, so the second
	// waits behind it and the third joins the second.
	first := d.DeployAsync(Request{Stack: "app", Trigger: TriggerCommand, Ref: "refs/tags/v1"})
	for deadline := time.Now().Add(5 * time.Second); len(e.composeUpCalls(t)) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first deploy never reached compose up")
		}
	}
	second := d.DeployAsync(Request{Stack: "app", Trigger: TriggerCommand, Ref: "refs/tags/v2"})
	third := d.DeployAsync(Request{Stack: "app", Trigger: TriggerCommand, Ref: "refs/tags/v3"})
	if err := os.WriteFile(gate, nil, 0644); err != nil {
		t.Fatal(err)
	}

	for name, wait := range map[string]func(context.Context) Result{"first": first, "second": second, "third": third} {
		if res := wait(t.Context()); res.Err != nil {
			t.Errorf("%s deploy: %v", name, res.Err)
		}
	}
	if ups := e.composeUpCalls(t); len(ups) != 2 {
		t.Errorf("compose up ran %d times, want 2", len(ups))
	}
	version := deployedVersion(t, filepath.Join(e.servicesDir, "app"))
	if !strings.HasPrefix(version, "refs/tags/v3@") {
		t.Errorf("version = %q, want the newest ref v3", version)
	}
}

// With auto_deploy off a sync may not deploy the stack, but the app push that it
// joins may.
func TestDeployAsync_SyncKeepsTheWaitingAppPush(t *testing.T) {
	e := newPipelineEnv(t)
	stack := repoStack()
	stack.Secrets, stack.AutoDeploy = nil, false
	d := e.deployer(map[string]config.Stack{"app": stack})
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	ups := len(e.composeUpCalls(t))
	gate := filepath.Join(t.TempDir(), "gate")
	t.Setenv("HERALD_TEST_DOCKER_GATE", gate)
	running := d.DeployAsync(Request{Stack: "app", Trigger: TriggerAppPush, Ref: "refs/tags/v1"})
	for deadline := time.Now().Add(5 * time.Second); len(e.composeUpCalls(t)) == ups; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first deploy never reached compose up")
		}
	}
	push := d.DeployAsync(Request{Stack: "app", Trigger: TriggerAppPush, Ref: "refs/tags/v2", Commit: "abc"})
	sync := d.DeployAsync(Request{Stack: "app", Trigger: TriggerServerPush, Commit: "def"})
	if err := os.WriteFile(gate, nil, 0644); err != nil {
		t.Fatal(err)
	}
	for name, wait := range map[string]func(context.Context) Result{"running": running, "app push": push, "sync": sync} {
		if res := wait(t.Context()); res.Outcome != Deployed {
			t.Errorf("%s = %+v, want deployed", name, res)
		}
	}
	rec := record(t, filepath.Join(e.servicesDir, "app"))
	if !strings.HasPrefix(rec.Deployed.Version, "refs/tags/v2@") || rec.Attempt.Trigger != TriggerAppPush || rec.Attempt.Commit != "abc" {
		t.Errorf("record = %+v, %+v; want the app push of v2", rec.Deployed, rec.Attempt)
	}
}

// Whoever waits for a deploy is far from the log: the error must say where it
// stopped and why.
func TestDeployAsync_FailureNamesStepAndCause(t *testing.T) {
	e := newPipelineEnv(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL_UP", "1")
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})

	res := d.DeployAsync(Request{Stack: "app", Trigger: TriggerCommand})(t.Context())

	if res.Outcome != Failed || res.Step != "Compose up" || !strings.Contains(res.Message, "fake compose up failure") {
		t.Fatalf("result = %+v, want failed at Compose up with compose's own message", res)
	}
}

func TestDeployAsync_WaitEndsWithItsContext(t *testing.T) {
	e := newPipelineEnv(t)
	gate := filepath.Join(t.TempDir(), "gate")
	t.Setenv("HERALD_TEST_DOCKER_GATE", gate)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})
	wait := d.DeployAsync(Request{Stack: "app", Trigger: TriggerCommand})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if res := wait(ctx); res.Outcome != Deploying {
		t.Errorf("wait = %+v, want deploying: nobody knows the result yet", res)
	}

	if err := os.WriteFile(gate, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if res := wait(t.Context()); res.Outcome != Deployed {
		t.Errorf("the deploy itself = %+v, want it unharmed by the caller leaving", res)
	}
}

func TestDeployAsync_WaitsForLimiterCapacity(t *testing.T) {
	e := newPipelineEnv(t)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})
	d.Limiter = NewLimiter(1)
	d.Limiter.Close()

	if err := d.DeployAsync(Request{Stack: "app", Trigger: TriggerCommand})(t.Context()).Err; !errors.Is(err, ErrLimiterClosed) {
		t.Errorf("wait = %v, want ErrLimiterClosed", err)
	}

	if calls := e.dockerCalls(t); len(calls) != 0 {
		t.Errorf("deploy ran although the limiter admitted nothing: %q", calls)
	}
}

// In the daemon there is no UI stream, so compose output must reach the log —
// otherwise a failed webhook deploy leaves only "exit status 1" in the journal.
func TestDeploy_DaemonLogsComposeOutputOnFailure(t *testing.T) {
	e := newPipelineEnv(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL_UP", "1")
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})
	var logs strings.Builder
	d.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	if err := deploy(d, "app"); err == nil {
		t.Fatal("Deploy succeeded although compose up failed")
	}

	if !strings.Contains(logs.String(), "fake compose up failure") {
		t.Errorf("compose stderr missing from daemon log:\n%s", logs.String())
	}
}

func TestDown_AfterDeploy(t *testing.T) {
	e := newPipelineEnv(t)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})
	if err := deploy(d, "app"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	if err := d.Down(context.Background(), "app", true); err != nil {
		t.Fatalf("Down: %v", err)
	}

	dir := filepath.Join(e.servicesDir, "app")
	calls := e.dockerCalls(t)
	want := fmt.Sprintf("compose --project-name herald-app --env-file %s -f %s -f %s --progress plain down --remove-orphans --volumes",
		filepath.Join(dir, ".env"), filepath.Join(dir, "repo", "compose.yml"), filepath.Join(dir, "compose.override.yml"))
	if got := calls[len(calls)-1]; got != want {
		t.Errorf("last docker call = %q, want %q", got, want)
	}
}

func TestDown_PathStackFindsComposeFile(t *testing.T) {
	e := newPipelineEnv(t)
	repoDir := filepath.Join(e.servicesDir, "wiki", "repo")
	if err := os.MkdirAll(repoDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "compose.yaml"), []byte("services: {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	d := e.deployer(map[string]config.Stack{"wiki": {Path: "stacks/wiki", Domain: "wiki.example.com"}})

	if err := d.Down(context.Background(), "wiki", false); err != nil {
		t.Fatalf("Down: %v", err)
	}

	// Never fully deployed: no .env or override yet, so neither is passed.
	want := "compose --project-name herald-wiki -f " + filepath.Join(repoDir, "compose.yaml") + " --progress plain down --remove-orphans"
	if calls := e.dockerCalls(t); len(calls) != 1 || calls[0] != want {
		t.Errorf("docker calls = %q, want [%q]", calls, want)
	}
}
