package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/webhook"
)

func TestLocalSignalPullReloadRedeployChanged(t *testing.T) {
	cfg, name := autoDeployConfig(t), "app"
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
	write(filepath.Join(repo, "head"), "old\n", 0644)
	if err := os.MkdirAll(filepath.Join(repo, "app"), 0755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(repo, "app", "compose.yml"), "services:\n  app:\n    expose: [\"80\"]\n", 0644)
	entry := cfg.Stacks[name]
	writeRecord(t, cfg, name, deployer.Record{Approved: time.Now(), Deployed: &deployer.DeployedRecord{Version: "path@old", Entry: &entry}})
	write(filepath.Join(dir, "git"), `#!/bin/sh
shift 4
case "$1" in
 rev-parse) cat head ;;
 pull) echo new > head ;;
 diff) exit 1 ;;
 *) exit 1 ;;
esac
`, 0755)
	write(filepath.Join(dir, "docker"), "#!/bin/sh\nexit 1\n", 0755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	live := config.NewLive(cfg)
	fd := &fakeDeployer{result: deployer.Result{Outcome: deployer.Deployed}}
	r := &Runner{DataDir: dir, Logger: discardLogger(t), Secrets: secrets.NewStore(dir), Config: live, Deployer: fd,
		Reload: func() (*config.Config, error) {
			head, err := os.ReadFile(filepath.Join(repo, "head"))
			if err != nil || string(head) != "new\n" {
				t.Errorf("reload ran before pull: %q, %v", head, err)
			}
			updated := *cfg
			updated.Server.Name = "reloaded"
			return &updated, nil
		},
	}
	var posted []string
	r.PostCommitStatus = func(_ context.Context, sha, state, description string) error {
		posted = append(posted, sha+" "+state+" "+description)
		return nil
	}
	done := make(chan *Report, 1)
	s := &webhook.Server{OnSync: func() any {
		rep := r.Run(context.Background(), Options{Pull: true, Webhooks: ReconcileDelta})
		done <- rep
		return rep.Receipt(repo)
	}}
	req := httptest.NewRequest(http.MethodPost, "/sync", nil)
	response := httptest.NewRecorder()
	s.ControlHandler().ServeHTTP(response, req)
	var receipt Receipt
	if err := json.Unmarshal(response.Body.Bytes(), &receipt); err != nil || response.Code != http.StatusOK {
		t.Fatalf("signal reply = %d %s, %v", response.Code, response.Body, err)
	}
	if receipt.Commit != "new" || receipt.Outcome != OutcomeSuccess || len(receipt.Stacks) != 1 || receipt.Stacks[0].Outcome != "deployed" {
		t.Fatalf("receipt = %+v, want one deployed stack at commit new", receipt)
	}
	select {
	case rep := <-done:
		if !rep.ServerRepo.Pulled || rep.ServerRepo.OldHEAD != "old" || rep.ServerRepo.NewHEAD != "new" || !rep.Config.Loaded {
			t.Fatalf("maintenance report = %+v", rep)
		}
		if live.Load().Server.Name != "reloaded" {
			t.Fatal("config reload not published")
		}
		if fd.stacks() != name || fd.requests[0].Commit != "new" {
			t.Fatalf("deploys = %+v", fd.requests)
		}
		if want := []string{"new pending deploying app", "new success deployed app"}; !slices.Equal(posted, want) {
			t.Fatalf("commit statuses = %q, want %q", posted, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("signal did not complete maintenance")
	}
}

func TestReconcileNonGitHubServerRepoSkipped(t *testing.T) {
	cfg := mustConfig(t, nil)
	cfg.Server.GithubToken = "unused-token"
	dir := t.TempDir()
	// A broken state file must never be read when there are no GitHub repos.
	if err := os.WriteFile(filepath.Join(dir, "webhooks.json"), []byte("invalid"), 0644); err != nil {
		t.Fatal(err)
	}
	r := &Runner{DataDir: dir, ServerRepo: ""}
	for _, mode := range []Reconcile{ReconcileFull, ReconcileDelta} {
		rep := &Report{}
		r.reconcileWebhooks(context.Background(), cfg, Options{Webhooks: mode}, rep)
		if !rep.Webhooks.Skipped || rep.Webhooks.Error != "" {
			t.Fatalf("webhooks = %+v", rep.Webhooks)
		}
	}
}

func TestMissingConfigBlocksDeploysAndLogsPath(t *testing.T) {
	cfg := autoDeployConfig(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "repo", "config.yml")
	var logs bytes.Buffer
	fd := &fakeDeployer{}
	live := config.NewLive(cfg)
	r := &Runner{DataDir: dir, Logger: slog.New(slog.NewTextHandler(&logs, nil)), Secrets: secrets.NewStore(dir), Config: live, Deployer: fd,
		Reload: func() (*config.Config, error) { return config.Load(path) }}
	rep := r.Run(context.Background(), Options{})
	if rep.Config.Loaded || !strings.Contains(rep.Config.Error, path) {
		t.Fatalf("config = %+v", rep.Config)
	}
	if len(fd.requests) != 0 {
		t.Fatalf("deploys = %+v", fd)
	}
	if live.Load() != cfg {
		t.Fatal("bad push replaced live config")
	}
	if !strings.Contains(logs.String(), path) || !strings.Contains(logs.String(), "deploying nothing") {
		t.Fatal(logs.String())
	}
}

// After a force-push the clone cannot follow. The push is blocked as a whole, and
// what the old checkout says must not deploy as if it were the pushed state.
func TestFailedPullDeploysNothing(t *testing.T) {
	cfg := autoDeployConfig(t)
	fd := &fakeDeployer{}
	r := newTestRunner(t, cfg, fd)
	if err := os.MkdirAll(filepath.Join(config.DataDir(r.DataDir).Repo(), ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\ncase \"$*\" in *pull*) echo 'fatal: Not possible to fast-forward' >&2; exit 1 ;; esac\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	rep := r.Run(t.Context(), Options{Pull: true})

	if len(fd.requests) != 0 {
		t.Errorf("deployed %s", fd.stacks())
	}
	if rc := rep.Receipt(""); rc.Outcome != OutcomeFailure || !strings.Contains(rc.Message, "Not possible to fast-forward") {
		t.Errorf("receipt = %+v", rc)
	}
}
