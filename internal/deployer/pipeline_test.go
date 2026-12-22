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
// git creates the destination with a one-service compose.yml on clone, prints
// fakeCommit for rev-parse, and succeeds for everything else.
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
	esac
	last="$a"
done
case "$mode" in
clone)
	mkdir -p "$last"
	printf 'services:\n  web:\n    image: example/web\n    expose: ["3000"]\n' > "$last/compose.yml"
	;;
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

	if err := d.Deploy(context.Background(), "app", ""); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	dir := filepath.Join(e.servicesDir, "app")
	if env := readFile(t, filepath.Join(dir, ".env")); !strings.Contains(env, "DB_PASSWORD=hunter2") {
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

	wantUp := fmt.Sprintf("compose --project-name herald-app --env-file %s -f %s -f %s --progress plain up -d --build --remove-orphans",
		filepath.Join(dir, ".env"), filepath.Join(dir, "repo", "compose.yml"), filepath.Join(dir, "compose.override.yml"))
	if ups := e.composeUpCalls(t); len(ups) != 1 || ups[0] != wantUp {
		t.Errorf("compose up calls = %q, want [%q]", ups, wantUp)
	}

	if got := strings.TrimSpace(readFile(t, filepath.Join(dir, "deployed_ref"))); got != "main@"+fakeCommit {
		t.Errorf("deployed_ref = %q, want %q", got, "main@"+fakeCommit)
	}
	if (Instance{Dir: dir}).ConfigDrifted(stack) {
		t.Error("ConfigDrifted = true right after a deploy")
	}
}

// A compose file from an app repo that reaches the host stops the deploy before
// compose up. The check renders the app's file without Herald's override, so
// host access granted in config.yml is not refused.
func TestDeploy_RefusesHostAccessFromAppRepo(t *testing.T) {
	e := newPipelineEnv(t)
	t.Setenv("HERALD_TEST_COMPOSE_CONFIG", `{"services":{"web":{"privileged":true}}}`)
	d := e.deployer(map[string]config.Stack{"app": {Repo: "acme/app", Branch: "main", Compose: "compose.yml", Domain: "app.example.com"}})

	err := d.Deploy(context.Background(), "app", "")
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

func TestDeploy_RefOverridesBranch(t *testing.T) {
	e := newPipelineEnv(t)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})

	if err := d.Deploy(context.Background(), "app", "refs/tags/v1.2.0"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	got := strings.TrimSpace(readFile(t, filepath.Join(e.servicesDir, "app", "deployed_ref")))
	if want := "refs/tags/v1.2.0@" + fakeCommit; got != want {
		t.Errorf("deployed_ref = %q, want %q", got, want)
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

	if err := d.Deploy(context.Background(), "wiki", ""); err != nil {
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
	if got := (Instance{Dir: dir}).DeployedIaCCommit(); got != fakeCommit {
		t.Errorf("DeployedIaCCommit = %q, want %q", got, fakeCommit)
	}
}

func TestDeploy_MissingSecretChangesNothing(t *testing.T) {
	e := newPipelineEnv(t)
	d := e.deployer(map[string]config.Stack{"app": repoStack()})

	err := d.Deploy(context.Background(), "app", "")
	if err == nil || !strings.Contains(err.Error(), "app/db_password") {
		t.Fatalf("Deploy error = %v, want one naming the missing secret", err)
	}

	if _, err := os.Stat(filepath.Join(e.servicesDir, "app")); !os.IsNotExist(err) {
		t.Errorf("deploy dir exists after preflight failure (stat err %v)", err)
	}
	if calls := e.dockerCalls(t); len(calls) != 0 {
		t.Errorf("docker called after preflight failure: %q", calls)
	}
}

func TestDeploy_ComposeUpFailureRecordsNoDeploy(t *testing.T) {
	e := newPipelineEnv(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL_UP", "1")
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})

	if err := d.Deploy(context.Background(), "app", ""); err == nil {
		t.Fatal("Deploy succeeded although compose up failed")
	}

	dir := filepath.Join(e.servicesDir, "app")
	for _, stamp := range []string{"deployed_ref", "deployed_config"} {
		if _, err := os.Stat(filepath.Join(dir, stamp)); !os.IsNotExist(err) {
			t.Errorf("%s written for a failed deploy (stat err %v)", stamp, err)
		}
	}
}

func TestDeploy_UnknownStack(t *testing.T) {
	e := newPipelineEnv(t)
	d := e.deployer(map[string]config.Stack{})

	if err := d.Deploy(context.Background(), "ghost", ""); err == nil || !strings.Contains(err.Error(), "ghost") {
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
	first := d.DeployAsync("app", "refs/tags/v1")
	for deadline := time.Now().Add(5 * time.Second); len(e.composeUpCalls(t)) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first deploy never reached compose up")
		}
	}
	second := d.DeployAsync("app", "refs/tags/v2")
	third := d.DeployAsync("app", "refs/tags/v3")
	if err := os.WriteFile(gate, nil, 0644); err != nil {
		t.Fatal(err)
	}

	for name, wait := range map[string]func(context.Context) error{"first": first, "second": second, "third": third} {
		if err := wait(t.Context()); err != nil {
			t.Errorf("%s deploy: %v", name, err)
		}
	}
	if ups := e.composeUpCalls(t); len(ups) != 2 {
		t.Errorf("compose up ran %d times, want 2", len(ups))
	}
	stamp := readFile(t, filepath.Join(e.servicesDir, "app", "deployed_ref"))
	if !strings.HasPrefix(stamp, "refs/tags/v3@") {
		t.Errorf("deployed_ref = %q, want the newest ref v3", stamp)
	}
}

// Whoever waits for a deploy is far from the log: the error must say where it
// stopped and why.
func TestDeployAsync_FailureNamesStageAndCause(t *testing.T) {
	e := newPipelineEnv(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL_UP", "1")
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})

	err := d.DeployAsync("app", "")(t.Context())

	var stage *StageError
	if !errors.As(err, &stage) || stage.Stage != "Compose up" {
		t.Fatalf("error = %#v, want a StageError for Compose up", err)
	}
	if !strings.Contains(err.Error(), "fake compose up failure") {
		t.Errorf("error = %q, want compose's own message in it", err)
	}
}

func TestDeployAsync_WaitEndsWithItsContext(t *testing.T) {
	e := newPipelineEnv(t)
	gate := filepath.Join(t.TempDir(), "gate")
	t.Setenv("HERALD_TEST_DOCKER_GATE", gate)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})
	wait := d.DeployAsync("app", "")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := wait(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("wait = %v, want context.Canceled while the deploy still runs", err)
	}

	if err := os.WriteFile(gate, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := wait(t.Context()); err != nil {
		t.Errorf("the deploy itself = %v, want it unharmed by the caller leaving", err)
	}
}

func TestDeployAsync_WaitsForLimiterCapacity(t *testing.T) {
	e := newPipelineEnv(t)
	stack := repoStack()
	stack.Secrets = nil
	d := e.deployer(map[string]config.Stack{"app": stack})
	d.Limiter = NewLimiter(1)
	d.Limiter.Close()

	if err := d.DeployAsync("app", "")(t.Context()); !errors.Is(err, ErrLimiterClosed) {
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

	if err := d.Deploy(context.Background(), "app", ""); err == nil {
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
	if err := d.Deploy(context.Background(), "app", ""); err != nil {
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
