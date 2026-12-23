package deployer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
)

// gitEnv is a deploy sandbox with real git: the app repo acme/app is a local
// repository that GitHub's URL is rewritten to.
type gitEnv struct {
	*pipelineEnv
	app string // working copy of acme/app
	bin string
}

func newGitEnv(t *testing.T) *gitEnv {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	e := &gitEnv{pipelineEnv: newPipelineEnv(t), bin: t.TempDir()}
	if err := os.Symlink(realGit, filepath.Join(e.bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", e.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	remotes := t.TempDir()
	e.app = filepath.Join(remotes, "acme", "app.git")
	gitConfig := filepath.Join(remotes, "gitconfig")
	write(t, gitConfig, "[user]\n\tname = t\n\temail = t@example.com\n[init]\n\tdefaultBranch = main\n[url \"file://"+remotes+"/\"]\n\tinsteadOf = https://github.com/\n")
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	e.push(t, "v1")
	return e
}

// push commits a new version of the app.
func (e *gitEnv) push(t *testing.T, version string) {
	t.Helper()
	write(t, filepath.Join(e.app, "compose.yml"), "services:\n  web:\n    image: example/web:"+version+"\n    expose: [\"3000\"]\n")
	e.git(t, e.app, "init", "-q")
	e.git(t, e.app, "add", "-A")
	e.git(t, e.app, "commit", "-q", "-m", version)
}

func (e *gitEnv) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func appStack() config.Stack {
	return config.Stack{Repo: "acme/app", Branch: "main", Compose: "compose.yml", Domain: "app.example.com"}
}

func appPush() Request { return Request{Stack: "app", Trigger: TriggerAppPush, Ref: "main"} }

// failDocker makes every docker call that contains arg fail.
func (e *gitEnv) failDocker(t *testing.T, arg string) {
	t.Helper()
	script := "#!/bin/sh\necho \"$*\" >> " + e.dockerLog + "\ncase \" $* \" in *\" " + arg + " \"*) echo \"" + arg + " went wrong\" >&2; exit 1 ;; *\" image inspect \"*) exit 1 ;; *\" config \"*) echo '{\"services\":{\"web\":{\"image\":\"x\"}}}' ;; esac\n"
	if err := os.WriteFile(filepath.Join(e.bin, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
}

// The running app may have mounted its clone, so a version that does not pass
// the check must leave every file of it alone.
func TestDeploy_BlockedVersionLeavesTheRunningFiles(t *testing.T) {
	for _, step := range []string{"pull", "build"} {
		t.Run(step, func(t *testing.T) {
			e := newGitEnv(t)
			d := e.deployer(map[string]config.Stack{"app": appStack()})
			if err := deploy(d, "app"); err != nil {
				t.Fatal(err)
			}
			live := filepath.Join(e.servicesDir, "app", "repo")
			write(t, filepath.Join(live, "data", "db"), "the app's own data")
			before := deployedVersion(t, filepath.Join(e.servicesDir, "app"))

			e.push(t, "v2")
			e.failDocker(t, step)
			ups := len(e.composeUpCalls(t))
			res := d.Deploy(t.Context(), appPush())

			if res.Outcome != Blocked || !strings.Contains(res.Message, step+" went wrong") {
				t.Fatalf("result = %+v, want blocked with docker's message", res)
			}
			if got := readFile(t, filepath.Join(live, "compose.yml")); !strings.Contains(got, "web:v1") {
				t.Errorf("the running app's files changed:\n%s", got)
			}
			if len(e.composeUpCalls(t)) != ups {
				t.Error("compose up ran")
			}
			if got := deployedVersion(t, filepath.Dir(live)); got != before {
				t.Errorf("deployed version = %q, want %q", got, before)
			}

			// The fixed version deploys, in the same directory.
			os.Remove(filepath.Join(e.bin, "docker"))
			e.push(t, "v3")
			if res := d.Deploy(t.Context(), appPush()); res.Outcome != Deployed {
				t.Fatalf("result = %+v", res)
			}
			if got := readFile(t, filepath.Join(live, "compose.yml")); !strings.Contains(got, "web:v3") {
				t.Errorf("files after the deploy:\n%s", got)
			}
			if got := readFile(t, filepath.Join(live, "data", "db")); got != "the app's own data" {
				t.Errorf("data = %q", got)
			}
			if want := "main@" + e.git(t, e.app, "rev-parse", "HEAD")[:7]; deployedVersion(t, filepath.Dir(live)) != want {
				t.Errorf("deployed version = %q, want %q", deployedVersion(t, filepath.Dir(live)), want)
			}
		})
	}
}

func TestDeploy_RepoStackBecomesPathStack(t *testing.T) {
	e := newGitEnv(t)
	stacks := map[string]config.Stack{"app": appStack()}
	d := e.deployer(stacks)
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.servicesDir, "app")
	write(t, filepath.Join(dir, "repo", "data", "db"), "keep me")
	source := filepath.Join(e.dataDir, "repo", "app")
	write(t, filepath.Join(source, "compose.yml"), "services:\n  web:\n    image: x\n    expose: [\"80\"]\n")
	e.git(t, filepath.Dir(source), "init", "-q")
	e.git(t, filepath.Dir(source), "add", "-A")
	e.git(t, filepath.Dir(source), "commit", "-q", "-m", "app")

	stacks["app"] = config.Stack{Path: "app", Domain: "app.example.com"}
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	if link, _ := os.Readlink(filepath.Join(dir, "repo")); link != source {
		t.Errorf("source links to %q, want %q", link, source)
	}
	old, _ := filepath.Glob(filepath.Join(dir, "repo.old-*", "data", "db"))
	if len(old) != 1 || readFile(t, old[0]) != "keep me" {
		t.Errorf("the old clone, with the app's data, is gone: %v", old)
	}
	if ups := e.composeUpCalls(t); !strings.HasSuffix(ups[len(ups)-1], "--force-recreate") {
		t.Errorf("containers keep the old files: %q", ups[len(ups)-1])
	}

	// And back: the link goes, the server repo's files stay.
	stacks["app"] = appStack()
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	if !isClone(filepath.Join(dir, "repo")) || readFile(t, filepath.Join(source, "compose.yml")) == "" {
		t.Error("the stack is not a clone again")
	}
}

// No push starts an app that nobody has started on this server.
func TestDeploy_PushWaitsForThePerson(t *testing.T) {
	e := newGitEnv(t)
	stack := appStack()
	stack.AutoDeploy = true
	stack.Secrets = []config.SecretRef{{Key: "app/key", Type: "env", Target: "KEY"}}
	stacks := map[string]config.Stack{"app": stack}
	d := e.deployer(stacks)
	dir := filepath.Join(e.servicesDir, "app")

	for _, trigger := range []Trigger{TriggerAppPush, TriggerServerPush, TriggerDaemonStart} {
		res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: trigger})
		if res.Outcome != NeedsDeploy || !strings.Contains(res.Message, "herald deploy app") || !strings.Contains(res.Message, "app/key") {
			t.Errorf("%s: %+v, want needs deploy with the command and the missing secret", trigger, res)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("a push left something behind: %v", err)
	}

	// The person's deploy is blocked, but the approval holds: the next push may.
	if res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerCommand}); res.Outcome != Blocked {
		t.Fatalf("result = %+v", res)
	}
	if err := e.store.Set("app/key", "k"); err != nil {
		t.Fatal(err)
	}
	if res := d.Deploy(t.Context(), appPush()); res.Outcome != Deployed {
		t.Fatalf("push after the approval: %+v", res)
	}

	if err := d.Down(t.Context(), "app", false); err != nil {
		t.Fatal(err)
	}
	if res := d.Deploy(t.Context(), appPush()); res.Outcome != NeedsDeploy || !strings.Contains(res.Message, "herald down") {
		t.Errorf("push after herald down: %+v, want needs deploy", res)
	}
	if _, ok := RunningStack(e.servicesDir, "app"); ok {
		t.Error("a stopped stack still claims its domain")
	}

	// auto_deploy gates server pushes only.
	if res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerCommand}); res.Outcome != Deployed {
		t.Fatalf("result = %+v", res)
	}
	stack.AutoDeploy = false
	stacks["app"] = stack
	if res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerServerPush}); res.Outcome != NeedsDeploy {
		t.Errorf("server push without auto_deploy: %+v", res)
	}
	if res := d.Deploy(t.Context(), appPush()); res.Outcome != Deployed {
		t.Errorf("app push without auto_deploy: %+v", res)
	}
}

func TestDeploy_BrokenEntryIsBlockedAndTheAppRunsOn(t *testing.T) {
	e := newGitEnv(t)
	d := e.deployer(map[string]config.Stack{"app": appStack()})
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	calls := len(e.dockerCalls(t))
	cfg := *d.Config.Load()
	cfg.InvalidStacks = map[string]error{"app": errors.New(`stack "app": port "http"`)}
	d.Config.Store(&cfg)

	res := d.Deploy(t.Context(), appPush())
	if res.Outcome != Blocked || !strings.Contains(res.Message, `port "http"`) {
		t.Errorf("result = %+v, want blocked with the mistake", res)
	}
	if len(e.dockerCalls(t)) != calls {
		t.Error("docker was asked to do something")
	}
}

// compose up says yes to an app that crashes a second later.
func TestDeploy_CrashAfterTheStartIsFailed(t *testing.T) {
	e := newGitEnv(t)
	d := e.deployer(map[string]config.Stack{"app": appStack()})
	state := "degraded"
	d.State = func(context.Context, config.Stack, Instance, string) (int, int, string, error) {
		return 1, 2, state, nil
	}

	res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerCommand})
	if res.Outcome != Failed || res.Step != "Still running" || res.State != "degraded" {
		t.Errorf("result = %+v, want failed at Still running", res)
	}
	state = "running"
	if res := d.Deploy(t.Context(), appPush()); res.Outcome != Deployed || res.State != "running" {
		t.Errorf("result = %+v, want deployed", res)
	}
}

func TestDeploy_TagPatternStackStaysOnItsTag(t *testing.T) {
	e := newGitEnv(t)
	e.git(t, e.app, "tag", "v1")
	e.push(t, "unreleased")
	stack := appStack()
	stack.TagPattern = "v*"
	stacks := map[string]config.Stack{"app": stack}
	d := e.deployer(stacks)
	if res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerCommand, Ref: "refs/tags/v1"}); res.Outcome != Deployed {
		t.Fatalf("result = %+v", res)
	}

	stack.Domain, stack.AutoDeploy = "new.example.com", true
	stacks["app"] = stack
	res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerServerPush})
	if res.Outcome != Deployed || !strings.HasPrefix(res.Version, "refs/tags/v1@") {
		t.Errorf("result = %+v, want the tag that ran, not the branch", res)
	}

	// A tag that was blocked is still the one to deploy.
	e.git(t, e.app, "tag", "v2")
	e.failDocker(t, "pull")
	d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerAppPush, Ref: "refs/tags/v2"})
	os.Remove(filepath.Join(e.bin, "docker"))
	if res := d.Deploy(t.Context(), Request{Stack: "app", Trigger: TriggerCommand}); !strings.HasPrefix(res.Version, "refs/tags/v2@") {
		t.Errorf("result = %+v, want the newer tag again", res)
	}
}

// The daemon and `herald deploy` are two processes; the lock is what they share.
func TestDeploy_WaitsForAnotherProcess(t *testing.T) {
	e := newGitEnv(t)
	d := e.deployer(map[string]config.Stack{"app": appStack()})
	inst := Instance{Dir: filepath.Join(e.servicesDir, "app")}
	if err := inst.createDir(); err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := inst.tryLock()
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if !inst.Deploying() {
		t.Error("the other deploy is not visible")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	if res := d.Deploy(ctx, Request{Stack: "app", Trigger: TriggerCommand}); res.Outcome != Blocked || !strings.Contains(res.Message, "still running") {
		t.Errorf("result = %+v, want blocked by the other deploy", res)
	}
	unlock()
	if inst.Deploying() {
		t.Error("the lock is still held")
	}
	if err := deploy(d, "app"); err != nil {
		t.Error(err)
	}
}

func TestEndInterrupted(t *testing.T) {
	services := t.TempDir()
	for name, a := range map[string]Attempt{
		"cut":  {Trigger: TriggerAppPush, Commit: "abc", Step: "Compose up", Started: time.Now()},
		"busy": {Trigger: TriggerCommand, Step: "Build images", Started: time.Now()},
		"done": {Trigger: TriggerAppPush, Outcome: Deployed, Started: time.Now(), Ended: time.Now()},
	} {
		inst := Instance{Dir: filepath.Join(services, name)}
		if err := inst.createDir(); err != nil {
			t.Fatal(err)
		}
		if err := inst.save(&Record{Approved: time.Now(), Attempt: &a}); err != nil {
			t.Fatal(err)
		}
	}
	unlock, _, err := Instance{Dir: filepath.Join(services, "busy")}.tryLock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	got, err := EndInterrupted(services)
	if err != nil || len(got) != 1 || got[0].Stack != "cut" || got[0].Attempt.Commit != "abc" {
		t.Fatalf("interrupted = %+v, %v; want only cut", got, err)
	}
	if a := record(t, filepath.Join(services, "cut")).Attempt; a.Outcome != Failed || a.Step != "Compose up" || a.Ended.IsZero() {
		t.Errorf("attempt = %+v", a)
	}
	if again, _ := EndInterrupted(services); len(again) != 0 {
		t.Errorf("found again: %+v", again)
	}
}

func TestCompare(t *testing.T) {
	repo := t.TempDir()
	e := newGitEnv(t)
	write(t, filepath.Join(repo, "wiki", "compose.yml"), "v1")
	write(t, filepath.Join(repo, "other", "f"), "v1")
	e.git(t, repo, "init", "-q")
	commit := func() string {
		e.git(t, repo, "add", "-A")
		e.git(t, repo, "commit", "-q", "-m", "x")
		return e.git(t, repo, "rev-parse", "--short", "HEAD")
	}
	first := commit()
	stack := config.Stack{Path: "wiki", Domain: "wiki.example.com"}
	rec := &Record{Approved: time.Now(), Deployed: &DeployedRecord{Version: "path@" + first, Entry: &stack}}
	check := func(what string, stack config.Stack, want Comparison) {
		t.Helper()
		if got, _ := Compare(t.Context(), repo, stack, rec); got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}

	check("just deployed", stack, Same)
	write(t, filepath.Join(repo, "other", "f"), "v2")
	commit()
	check("another directory changed", stack, Same)
	write(t, filepath.Join(repo, "wiki", "compose.yml"), "v2")
	commit()
	check("its directory changed", stack, Changed)
	write(t, filepath.Join(repo, "wiki", "compose.yml"), "v1")
	commit()
	check("reverted before any deploy", stack, Same)
	rec.Attempt = &Attempt{Trigger: TriggerServerPush}
	rec.end(Blocked, "")
	check("reverted after v2 was blocked", stack, Same)
	rec.end(Failed, "")
	check("reverted after v2 broke the app", stack, Changed)
	rec.end(Blocked, "")
	check("reverted after v2 broke the app and v3 was blocked", stack, Changed)
	if !rec.Pending(stack, Changed) {
		t.Error("status would not show that the app runs a broken version")
	}
	rec.end(Deployed, "")
	check("deployed again", stack, Same)
	rec.Attempt = nil
	moved := stack
	moved.Domain = "docs.example.com"
	check("its entry changed", moved, Changed)
	rec.Deployed.Version = "path@deadbeef"
	check("the commit is gone", stack, Changed)
	rec.Deployed = nil
	check("the first deploy failed", stack, Changed)
	rec.Approved = time.Time{}
	check("nobody approved it", stack, New)

	app := appStack()
	rec = &Record{Approved: time.Now(), Deployed: &DeployedRecord{Version: "main@abc", Entry: &app},
		Attempt: &Attempt{Trigger: TriggerAppPush, Outcome: Failed}}
	check("an app push failed", app, Same)
}

// An upgrade from Herald 5 stops nothing: what it deployed counts as approved.
func TestRecord_FromHerald5(t *testing.T) {
	stack := appStack()
	setup := func(hash string) Instance {
		inst := Instance{Dir: filepath.Join(t.TempDir(), "app")}
		write(t, filepath.Join(inst.Dir, "deployed_ref"), "main@abc1234\n")
		write(t, filepath.Join(inst.Dir, "deployed_config"), hash)
		return inst
	}
	inst := setup(stack.Hash())
	if got, _ := Compare(t.Context(), "", stack, record(t, inst.Dir)); got != Same {
		t.Errorf("unchanged stack is %q", got)
	}
	if err := inst.AdoptOldRecord(stack); err != nil {
		t.Fatal(err)
	}
	rec := record(t, inst.Dir)
	if rec.Approved.IsZero() || rec.Deployed.Version != "main@abc1234" || rec.Deployed.Entry == nil {
		t.Errorf("record = %+v", rec)
	}
	if info, err := os.Stat(filepath.Join(inst.Dir, "record.json")); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("record.json: %v, %v; want it readable by its owner only", info, err)
	}
	if _, err := os.Stat(filepath.Join(inst.Dir, "deployed_ref")); !os.IsNotExist(err) {
		t.Error("the old stamp would bring the approval back")
	}

	inst = setup("an older entry")
	if err := inst.AdoptOldRecord(stack); err != nil {
		t.Fatal(err)
	}
	if got, _ := Compare(t.Context(), "", stack, record(t, inst.Dir)); got != Changed {
		t.Errorf("stack whose entry changed during the upgrade is %q", got)
	}
	if err := (Instance{Dir: filepath.Join(t.TempDir(), "new")}).AdoptOldRecord(stack); err != nil {
		t.Errorf("a stack without a deploy dir: %v", err)
	}
}

func TestOrphansAndDown(t *testing.T) {
	e := newQuadletEnv(t)
	savedQuadlet, savedNative := quadletDir, nativeUnitDir
	t.Cleanup(func() { quadletDir, nativeUnitDir = savedQuadlet, savedNative })
	quadletDir, nativeUnitDir = t.TempDir(), t.TempDir()
	write(t, filepath.Join(quadletDir, "mail", "mail.container"), "")
	write(t, filepath.Join(quadletDir, "chat", "chat.container"), "")
	write(t, filepath.Join(quadletDir, ".new-123", "x"), "")
	write(t, filepath.Join(nativeUnitDir, "herald-anvil.service"), "# Written by the herald helper for native stack anvil. Edits are overwritten on the next deploy.\n[Unit]\n")
	write(t, filepath.Join(nativeUnitDir, "herald-helper.service"), "[Unit]\n")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >> "+e.dockerLog+
		"\ncase \"$*\" in *' ls '*) echo '[{\"Name\":\"herald-caddy\"},{\"Name\":\"herald-blog\"},{\"Name\":\"herald-broken\"},{\"Name\":\"mine\"}]' ;; esac\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	d := e.deployer()
	native := &fakeNative{}
	d.Helper = bothFakes{native, e.runtime}
	cfg := *d.Config.Load()
	cfg.InvalidStacks = map[string]error{"broken": errors.New("x")}
	d.Config.Store(&cfg)

	got := Orphans(t.Context(), &cfg)
	want := []Orphan{{"blog", config.RuntimeCompose}, {"chat", config.RuntimeQuadlet}, {"anvil", config.RuntimeNative}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("orphans = %v, want %v", got, want)
	}
	for _, o := range got {
		if err := d.Down(t.Context(), o.Name, false); err != nil {
			t.Errorf("down %s: %v", o.Name, err)
		}
	}
	calls := e.dockerCalls(t)
	if last := calls[len(calls)-1]; !strings.Contains(strings.Join(calls, "\n"), "compose --project-name herald-blog --progress plain down --remove-orphans") {
		t.Errorf("compose down of the orphan is missing; last call %q", last)
	}
	if strings.Join(e.runtime.downed, ",") != "chat" || strings.Join(native.downed, ",") != "anvil" {
		t.Errorf("helper stopped %v and %v", e.runtime.downed, native.downed)
	}
	if err := d.Down(t.Context(), "nothing", false); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("down of a stack that is nowhere: %v", err)
	}
}

// Compose is fake here, but it answers with the paths of the directory it was
// asked about, as the real one does.
func (e *gitEnv) mountsData(t *testing.T, running string) {
	t.Helper()
	script := "#!/bin/sh\necho \"$*\" >> " + e.dockerLog + `
case " $* " in
*" ps -q "*) echo abc ;;
*" inspect --format "*) echo "` + running + `" ;;
*" config "*) echo "{\"services\":{\"web\":{\"image\":\"x\",\"volumes\":[{\"type\":\"bind\",\"source\":\"$PWD/data/files\"}]}}}" ;;
esac
`
	if err := os.WriteFile(filepath.Join(e.bin, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
}

// The next version is checked in a clean clone. The clone that compose up uses
// also holds what the app's containers left in it.
func TestDeploy_LinkLeftInTheCloneIsNoMount(t *testing.T) {
	e := newGitEnv(t)
	d := e.deployer(map[string]config.Stack{"app": appStack()})
	e.mountsData(t, "")
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(e.servicesDir, "app", "repo", "data")); err != nil {
		t.Fatal(err)
	}
	ups := len(e.composeUpCalls(t))
	e.push(t, "v2")
	res := d.Deploy(t.Context(), appPush())
	if res.Outcome != Failed || !strings.Contains(res.Message, "outside the repo") {
		t.Errorf("result = %+v, want a refused mount", res)
	}
	if len(e.composeUpCalls(t)) != ups {
		t.Error("compose up ran")
	}
}

// A running container could put the link there between the check and compose up.
func TestDeploy_MountBelowARunningMountIsBlocked(t *testing.T) {
	e := newGitEnv(t)
	d := e.deployer(map[string]config.Stack{"app": appStack()})
	e.mountsData(t, "")
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	e.mountsData(t, filepath.Join(e.servicesDir, "app", "repo", "data"))
	res := d.Deploy(t.Context(), appPush())
	if res.Outcome != Blocked || !strings.Contains(res.Message, "herald down") {
		t.Errorf("result = %+v, want blocked", res)
	}
}

// The app still runs v2, whose deploy failed, when v3 is blocked. Going back to v1
// looks unchanged to git and has to deploy.
func TestDeploy_RevertAfterFailedAndBlocked(t *testing.T) {
	e := newGitEnv(t)
	stack := config.Stack{Path: "app", Domain: "app.example.com", AutoDeploy: true}
	d := e.deployer(map[string]config.Stack{"app": stack})
	repo := filepath.Join(e.dataDir, "repo")
	push := func(image string) {
		t.Helper()
		write(t, filepath.Join(repo, "app", "compose.yml"), "services:\n  web:\n    image: "+image+"\n    expose: [\"80\"]\n")
		e.git(t, repo, "init", "-q")
		e.git(t, repo, "add", "-A")
		e.git(t, repo, "commit", "-q", "-m", image)
	}
	compare := func() Comparison {
		t.Helper()
		got, err := Compare(t.Context(), repo, stack, record(t, filepath.Join(e.servicesDir, "app")))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	serverPush := Request{Stack: "app", Trigger: TriggerServerPush}

	push("v1")
	if err := deploy(d, "app"); err != nil {
		t.Fatal(err)
	}
	push("v2")
	e.failDocker(t, "up")
	if res := d.Deploy(t.Context(), serverPush); res.Outcome != Failed {
		t.Fatalf("v2 = %+v, want failed", res)
	}
	push("v3")
	e.failDocker(t, "pull")
	if res := d.Deploy(t.Context(), serverPush); res.Outcome != Blocked {
		t.Fatalf("v3 = %+v, want blocked", res)
	}
	push("v1")
	if got := compare(); got != Changed {
		t.Fatalf("back at v1 the stack is %q, want changed", got)
	}
	os.Remove(filepath.Join(e.bin, "docker"))
	if res := d.Deploy(t.Context(), serverPush); res.Outcome != Deployed {
		t.Fatalf("v1 = %+v, want deployed", res)
	}
	if got := compare(); got != Same {
		t.Errorf("after the deploy the stack is %q", got)
	}
}
