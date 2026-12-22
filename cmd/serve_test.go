package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	bootstrap "github.com/nogo/herald/internal/init"
	"github.com/nogo/herald/internal/maintenance"
	"github.com/nogo/herald/internal/status"
)

// Run the real CLI in a child process so serve can handle SIGTERM without
// changing the test process's signal handlers or Cobra globals.
func TestHeraldProcess(t *testing.T) {
	if os.Getenv("HERALD_TEST_PROCESS") != "1" {
		return
	}
	settleTime = 0 // docker is fake: there is no app to wait for
	for i, arg := range os.Args {
		if arg == "--" {
			rootCmd.SetArgs(os.Args[i+1:])
			Execute()
			os.Exit(0)
		}
	}
	os.Exit(2)
}

func heraldProcess(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestHeraldProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "HERALD_TEST_PROCESS=1")
	return cmd
}

func waitFor(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if check() {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("timed out waiting for daemon")
		case <-tick.C:
		}
	}
}

func TestServeNonGitHubOriginSignalStatus(t *testing.T) {
	for _, origin := range []string{"/srv/server.git", "ssh://operator@server/srv/server.git"} {
		t.Run(origin, func(t *testing.T) {
			dir := t.TempDir()
			repo := filepath.Join(dir, "repo")
			if err := os.MkdirAll(filepath.Join(repo, ".git"), 0755); err != nil {
				t.Fatal(err)
			}
			write := func(path, value string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(path, []byte(value), mode); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(repo, "origin"), origin, 0644)
			write(filepath.Join(repo, "head"), "aaaaaaa\n", 0644)
			write(filepath.Join(repo, "upstream-head"), "aaaaaaa\n", 0644)
			cfgPath := filepath.Join(repo, "config.yml")
			configText := "server:\n  name: initial\n  deploy_domain: deploy.example.com\n  acme_email: ops@example.com\n  services_dir: " + dir + "/services\n"
			write(cfgPath, configText, 0644)
			write(filepath.Join(repo, "upstream-config"), configText, 0644)
			// Fake Git reads origin and HEAD from the clone's working directory; pull
			// advances both HEAD and config to the state supplied by the simulated push.
			write(filepath.Join(dir, "git"), `#!/bin/sh
shift 4
case "$1" in
 remote) cat origin ;;
 rev-parse) cat head ;;
 pull) cp upstream-head head; cp upstream-config config.yml ;;
 *) exit 1 ;;
esac
`, 0755)
			write(filepath.Join(dir, "docker"), "#!/bin/sh\nexit 1\n", 0755)
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			p := ln.Addr().(*net.TCPAddr).Port
			ln.Close()
			log, err := os.Create(filepath.Join(dir, "daemon.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			daemon := heraldProcess(t, "serve", "--data-dir", dir, "--port", strconv.Itoa(p))
			daemon.Stdout, daemon.Stderr = log, log
			if err := daemon.Start(); err != nil {
				t.Fatal(err)
			}
			stopped := false
			defer func() {
				if !stopped {
					daemon.Process.Kill()
					daemon.Wait()
				}
			}()
			client := &http.Client{Timeout: time.Second}
			waitFor(t, func() bool {
				resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", p))
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				return resp.StatusCode == http.StatusOK
			})
			waitFor(t, func() bool { rep, err := maintenance.LoadReport(dir); return err == nil && rep != nil })
			rep, err := maintenance.LoadReport(dir)
			if err != nil || !rep.Webhooks.Skipped || rep.Webhooks.Error != "" {
				t.Fatalf("startup webhooks: %+v, %v", rep, err)
			}
			write(filepath.Join(repo, "upstream-head"), "bbbbbbb\n", 0644)
			write(filepath.Join(repo, "upstream-config"), strings.Replace(configText, "initial", "updated", 1), 0644)
			output, err := heraldProcess(t, "signal", "--data-dir", dir).CombinedOutput()
			if err != nil || !bytes.Contains(output, []byte("herald: success bbbbbbb")) {
				t.Fatalf("signal: %s, %v", output, err)
			}
			waitFor(t, func() bool {
				rep, err := maintenance.LoadReport(dir)
				return err == nil && rep != nil && rep.ServerRepo.NewHEAD == "bbbbbbb" && rep.Config.Loaded
			})
			output, err = heraldProcess(t, "status", "--data-dir", dir, "--json").Output()
			if err == nil {
				t.Fatal("status exits 0 although Caddy, which this server needs, does not run")
			}
			var snapshot struct {
				status.ServerStatus
				NeedsAction bool `json:"needs_action"`
				Problems    []struct{ Label, Severity, Fix string }
			}
			if err := json.Unmarshal(output, &snapshot); err != nil {
				t.Fatalf("status JSON: %s: %v", output, err)
			}
			if snapshot.ServerRepoCommit != "bbbbbbb" || snapshot.ServerName != "updated" || !snapshot.NeedsAction || len(snapshot.Problems) == 0 || snapshot.Problems[0].Severity != "attention" {
				t.Fatalf("status = %+v", snapshot)
			}
			output, err = heraldProcess(t, "status", "--data-dir", dir).CombinedOutput()
			if err == nil || !bytes.Contains(output, []byte("Server repo  bbbbbbb")) {
				t.Fatalf("status: %s, %v", output, err)
			}
			write(filepath.Join(repo, "upstream-head"), "ccccccc\n", 0644)
			if err := os.Remove(filepath.Join(repo, "config.yml")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(repo, "upstream-config")); err != nil {
				t.Fatal(err)
			}
			if output, err := heraldProcess(t, "signal", "--data-dir", dir).CombinedOutput(); err == nil || !bytes.Contains(output, []byte("herald: failure ccccccc")) {
				t.Fatalf("signal: %s, %v; want exit code 1 and a failure receipt", output, err)
			}
			waitFor(t, func() bool {
				rep, err := maintenance.LoadReport(dir)
				return err == nil && rep != nil && rep.ServerRepo.NewHEAD == "ccccccc" && strings.Contains(rep.Config.Error, "config.yml")
			})
			logged, err := os.ReadFile(log.Name())
			if err != nil || !bytes.Contains(logged, []byte("deploying nothing")) || !bytes.Contains(logged, []byte(cfgPath)) {
				t.Fatalf("missing config log: %s, %v", logged, err)
			}
			resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", p))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatal(resp.Status)
			}
			daemon.Process.Signal(os.Interrupt)
			if err := daemon.Wait(); err != nil {
				t.Fatal(err)
			}
			stopped = true
			// A clean shutdown removes the control socket.
			if _, err := os.Stat(config.DataDir(dir).ControlSocket()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("control socket after shutdown: %v, want removed", err)
			}
			output, err = heraldProcess(t, "signal", "--data-dir", dir).CombinedOutput()
			if err == nil || !bytes.Contains(output, []byte("herald serve")) {
				t.Fatalf("offline signal: %s, %v", output, err)
			}
		})
	}
}

func TestServeEmptyBareRepo(t *testing.T) {
	dir := t.TempDir()
	var initOutput bytes.Buffer
	if err := bootstrap.InitBare(context.Background(), &initOutput, bootstrap.BareOptions{DataDir: dir, HeraldBin: "/bin/true"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	log, err := os.Create(filepath.Join(dir, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	daemon := heraldProcess(t, "serve", "--data-dir", dir, "--port", strconv.Itoa(p))
	daemon.Stdout, daemon.Stderr = log, log
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { daemon.Process.Kill(); daemon.Wait() }()
	client := &http.Client{Timeout: time.Second}
	waitFor(t, func() bool {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", p))
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	waitFor(t, func() bool {
		rep, err := maintenance.LoadReport(dir)
		return err == nil && rep != nil && strings.Contains(rep.Config.Error, "config.yml")
	})
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("No config yet\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "README"}, {"-c", "user.name=operator", "-c", "user.email=ops@example.com", "commit", "-m", "Initial repo"}, {"push", filepath.Join(dir, "server.git"), "main"}} {
		git := exec.Command("git", args...)
		git.Dir = work
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s, %v", args, out, err)
		}
	}
	if out, err := heraldProcess(t, "signal", "--data-dir", dir).CombinedOutput(); err == nil || !bytes.Contains(out, []byte("nothing deployed")) {
		t.Fatalf("signal: %s, %v; want a receipt that rejects the missing config", out, err)
	}
	waitFor(t, func() bool {
		rep, err := maintenance.LoadReport(dir)
		return err == nil && rep != nil && rep.ServerRepo.NewHEAD != "" && strings.Contains(rep.Config.Error, filepath.Join(dir, "repo", "config.yml"))
	})
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", p))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
}

func TestServeNoHTTPKeepsLocalSync(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(path, []byte("server:\n  name: host\n  services_dir: "+dir+"\n  acme_email: ops@example.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// An occupied port would prevent startup if serve attempted a TCP listener.
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	daemon := heraldProcess(t, "serve", "--config", path, "--data-dir", dir, "--no-http", "--port", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { daemon.Process.Kill(); daemon.Wait() }()
	waitFor(t, func() bool { _, err := os.Stat(config.DataDir(dir).ControlSocket()); return err == nil })
	if _, err := signalSync(t.Context(), config.DataDir(dir).ControlSocket()); err != nil {
		t.Fatal(err)
	}
}

// The promise of a bare-repo server: `git push` itself says whether the deploy
// worked. Real git, real hooks and the real daemon; only docker is fake.
func TestPushPrintsDeployResult(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	services := filepath.Join(dir, "services")
	// The hooks run this script as herald: the test binary's own CLI.
	herald := filepath.Join(bin, "herald")
	writeExecutable := func(path, script string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable(herald, fmt.Sprintf("#!/bin/sh\nHERALD_TEST_PROCESS=1 exec '%s' -test.run='^TestHeraldProcess$' -- \"$@\"\n", os.Args[0]))
	writeExecutable(filepath.Join(bin, "docker"), `#!/bin/sh
case " $* " in
*" config "*) echo '{"services":{"web":{"image":"x"}}}' ;;
*" image inspect "*) exit 1 ;;
*" ps "*) echo '{"Service":"web","State":"running"}' ;;
*" up "*|*" pull "*) if grep -q broken compose.yml; then echo "no such image: broken" >&2; exit 1; fi ;;
esac
`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := bootstrap.InitBare(t.Context(), io.Discard, bootstrap.BareOptions{DataDir: dir, HeraldBin: herald}); err != nil {
		t.Fatal(err)
	}
	daemon := heraldProcess(t, "serve", "--data-dir", dir, "--no-http")
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { daemon.Process.Kill(); daemon.Wait() }()
	waitFor(t, func() bool { _, err := os.Stat(config.DataDir(dir).ControlSocket()); return err == nil })

	work := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=operator", "-c", "user.email=ops@example.com"}, args...)...)
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s, %v", args, out, err)
		}
		return string(out)
	}
	push := func(image string) (string, maintenance.Receipt) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(work, "web"), 0755); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{
			"config.yml":      "server:\n  name: test\n  acme_email: ops@example.com\n  services_dir: " + services + "\nstacks:\n  web:\n    path: web\n    domain: web.example.com\n    auto_deploy: true\n",
			"web/compose.yml": "services:\n  web:\n    image: " + image + "\n    expose: [\"80\"]\n",
		} {
			if err := os.WriteFile(filepath.Join(work, name), []byte(text), 0644); err != nil {
				t.Fatal(err)
			}
		}
		git("add", "-A")
		git("commit", "-m", "web: "+image)
		out := git("push", filepath.Join(dir, "server.git"), "main")
		_, line, found := strings.Cut(out, "herald-receipt: ")
		if !found {
			t.Fatalf("push printed no receipt: %s", out)
		}
		line, _, _ = strings.Cut(line, "\n")
		var rc maintenance.Receipt
		if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &rc); err != nil {
			t.Fatalf("receipt %q: %v", line, err)
		}
		if head := strings.TrimSpace(git("rev-parse", "HEAD")); rc.Commit != head {
			t.Errorf("receipt is for commit %s, pushed %s", rc.Commit, head)
		}
		return out, rc
	}

	git("init", "-b", "main")
	out, rc := push("first")
	if rc.Outcome != maintenance.OutcomeSuccess || rc.Stacks[0].Outcome != deployer.NeedsDeploy || !strings.Contains(out, "sudo -iu herald herald deploy web") {
		t.Errorf("first push: %+v\n%s", rc, out)
	}
	deployed, err := heraldProcess(t, "deploy", "web", "--data-dir", dir, "--json").Output()
	var result struct{ Stacks []deployer.Result }
	if err != nil || json.Unmarshal(deployed, &result) != nil || result.Stacks[0].Outcome != deployer.Deployed {
		t.Fatalf("herald deploy --json: %s, %v", deployed, err)
	}
	out, rc = push("good")
	if rc.Outcome != maintenance.OutcomeSuccess || len(rc.Stacks) != 1 || rc.Stacks[0].State != "running" || !strings.Contains(out, "web: deployed, now running") {
		t.Errorf("good push: %+v\n%s", rc, out)
	}
	out, rc = push("broken")
	if rc.Outcome != maintenance.OutcomeFailure || rc.Stacks[0].Outcome != deployer.Blocked || rc.Stacks[0].Step != "Pull images" || !strings.Contains(rc.Stacks[0].Message, "no such image: broken") {
		t.Errorf("broken push: %+v\n%s", rc, out)
	}
	t.Logf("a blocked push looks like this:\n%s", out)

	// The problem stays visible after the push is gone.
	status, err := heraldProcess(t, "status", "--data-dir", dir).CombinedOutput()
	if err == nil || !strings.Contains(string(status), "web: blocked at Pull images") || !strings.Contains(string(status), "no such image: broken") {
		t.Errorf("status after a blocked push: %v\n%s", err, status)
	}
}

func TestReportAppDeploy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result deployer.Result
		want   []string
	}{
		{"success", deployer.Result{Outcome: deployer.Deployed}, []string{"pending deploying", "success deployed"}},
		{"failure keeps the error private", deployer.Result{Outcome: deployer.Failed, Step: "Compose up", Message: "password=hunter2"},
			[]string{"pending deploying", "failure failed at Compose up; herald status on the server says why"}},
		{"nobody approved the stack", deployer.Result{Outcome: deployer.NeedsDeploy},
			[]string{"pending deploying", "success needs deploy: a person has to start it on the server"}},
		{"no result yet", deployer.Result{Outcome: deployer.Deploying}, []string{"pending deploying"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posted []string
			reportAppDeploy(t.Context(), func(context.Context) deployer.Result { return tc.result }, func(state, description string) {
				posted = append(posted, state+" "+description)
			})
			if !slices.Equal(posted, tc.want) {
				t.Errorf("posted %q, want %q", posted, tc.want)
			}
		})
	}
}

// A commit whose deploy was cut off must not stay on pending.
func TestAnswerInterrupted(t *testing.T) {
	cfg := &config.Config{Stacks: map[string]config.Stack{"app": {Repo: "me/app"}}}
	var posted []string
	post := func(_ context.Context, _ *config.Config, repo, sha, stack, state, description string) error {
		posted = append(posted, strings.Join([]string{repo, sha, stack, state, description}, " | "))
		return nil
	}
	cut := func(stack string, trigger deployer.Trigger, sha string) deployer.Interrupted {
		return deployer.Interrupted{Stack: stack, Attempt: deployer.Attempt{Trigger: trigger, Commit: sha, Step: "Compose up", Message: "Herald stopped during this step"}}
	}

	if answerInterrupted(t.Context(), cfg, "me/server", []deployer.Interrupted{
		cut("app", deployer.TriggerAppPush, "a1"), cut("app", deployer.TriggerCommand, ""),
	}, post) {
		t.Error("an app push was taken for a server push")
	}
	if !answerInterrupted(t.Context(), cfg, "me/server", []deployer.Interrupted{cut("wiki", deployer.TriggerServerPush, "b2")}, post) {
		t.Error("the sync does not learn that a server push still waits")
	}
	want := []string{
		"me/app | a1 | app | failure | failed at Compose up; herald status on the server says why",
		"me/server | b2 |  | failure | wiki: failed at Compose up: Herald stopped during this step",
	}
	if !slices.Equal(posted, want) {
		t.Errorf("posted %q\nwant %q", posted, want)
	}
}
