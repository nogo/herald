package status

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
)

func TestParseComposePSOutput(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		cs, err := parseComposePSOutput([]byte(""))
		if err != nil || len(cs) != 0 {
			t.Errorf("got %v %v, want nil nil", cs, err)
		}
	})

	t.Run("empty array", func(t *testing.T) {
		cs, err := parseComposePSOutput([]byte("[]"))
		if err != nil || len(cs) != 0 {
			t.Errorf("got %v %v, want nil nil", cs, err)
		}
	})

	t.Run("json array single running", func(t *testing.T) {
		input := `[{"ID":"abc","Name":"herald-budget-app-1","State":"running"}]`
		cs, err := parseComposePSOutput([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) != 1 || cs[0].State != "running" {
			t.Errorf("got %v", cs)
		}
	})

	t.Run("json array mixed states", func(t *testing.T) {
		input := `[{"State":"running"},{"State":"exited"},{"State":"running"}]`
		cs, err := parseComposePSOutput([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) != 3 {
			t.Errorf("got %d containers, want 3", len(cs))
		}
	})

	t.Run("ndjson two containers", func(t *testing.T) {
		input := "{\"State\":\"running\"}\n{\"State\":\"exited\"}"
		cs, err := parseComposePSOutput([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) != 2 {
			t.Errorf("got %d containers, want 2", len(cs))
		}
		if cs[0].State != "running" || cs[1].State != "exited" {
			t.Errorf("unexpected states: %v", cs)
		}
	})

	t.Run("ndjson skips unparseable lines", func(t *testing.T) {
		input := "{\"State\":\"running\"}\nnot json\n{\"State\":\"exited\"}"
		cs, err := parseComposePSOutput([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) != 2 {
			t.Errorf("got %d containers, want 2", len(cs))
		}
	})
}

func TestComputeState(t *testing.T) {
	tests := []struct {
		name       string
		containers []containerPS
		wantUp     int
		wantTotal  int
		wantState  string
	}{
		{"no containers", nil, 0, 0, "stopped"},
		{"all running", []containerPS{{"running"}, {"running"}}, 2, 2, "running"},
		{"all exited", []containerPS{{"exited"}, {"exited"}}, 0, 2, "stopped"},
		{"degraded", []containerPS{{"running"}, {"exited"}}, 1, 2, "degraded"},
		{"single running", []containerPS{{"running"}}, 1, 1, "running"},
		{"running case insensitive", []containerPS{{"Running"}}, 1, 1, "running"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			up, total, state := computeState(tt.containers)
			if up != tt.wantUp || total != tt.wantTotal || state != tt.wantState {
				t.Errorf("got up=%d total=%d state=%q, want up=%d total=%d state=%q",
					up, total, state, tt.wantUp, tt.wantTotal, tt.wantState)
			}
		})
	}
}

func TestCollectWebhookStatuses_MissingFile(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		Server: config.Server{
			Name:         "test",
			DeployDomain: "example.com",
			ServicesDir:  dir,
		},
		Stacks: map[string]config.Stack{
			"myapp": {Repo: "nogo/myapp", Branch: "main", Domain: "myapp.example.com"},
		},
	}
	c := &StatusCollector{Config: config.NewLive(cfg), DataDir: dir}

	statuses, syncedAt := c.collectWebhookStatuses()
	if len(statuses) != 1 {
		t.Fatalf("got %d statuses, want 1", len(statuses))
	}
	if !statuses[0].Unknown {
		t.Error("expected Unknown=true when webhooks.json missing")
	}
	if !syncedAt.IsZero() {
		t.Error("expected zero SyncedAt when webhooks.json missing")
	}
}

func TestCollectWebhookStatuses_WithFile(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 3, 14, 10, 0, 0, 0, time.UTC)
	ws := &WebhookState{
		SyncedAt: ts,
		Repos: map[string]WebhookEntry{
			"nogo/myapp": {ID: 42, Registered: true},
		},
	}
	data, _ := json.MarshalIndent(ws, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "webhooks.json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Server: config.Server{
			Name:         "test",
			DeployDomain: "example.com",
			ServicesDir:  dir,
		},
		Stacks: map[string]config.Stack{
			"myapp": {Repo: "nogo/myapp", Branch: "main", Domain: "myapp.example.com"},
		},
	}
	c := &StatusCollector{Config: config.NewLive(cfg), DataDir: dir}

	statuses, syncedAt := c.collectWebhookStatuses()
	if len(statuses) != 1 {
		t.Fatalf("got %d statuses, want 1", len(statuses))
	}
	if !statuses[0].Registered {
		t.Error("expected Registered=true")
	}
	if statuses[0].ID != 42 {
		t.Errorf("got ID=%d, want 42", statuses[0].ID)
	}
	if !syncedAt.Equal(ts) {
		t.Errorf("got syncedAt=%v, want %v", syncedAt, ts)
	}
}

func TestCollectWebhookStatuses_UnregisteredRepo(t *testing.T) {
	dir := t.TempDir()
	ws := &WebhookState{
		SyncedAt: time.Now().UTC(),
		Repos:    map[string]WebhookEntry{},
	}
	data, _ := json.MarshalIndent(ws, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "webhooks.json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Server: config.Server{
			Name:         "test",
			DeployDomain: "example.com",
			ServicesDir:  dir,
		},
		Stacks: map[string]config.Stack{
			"myapp": {Repo: "nogo/myapp", Branch: "main", Domain: "myapp.example.com"},
		},
	}
	c := &StatusCollector{Config: config.NewLive(cfg), DataDir: dir}

	statuses, _ := c.collectWebhookStatuses()
	if len(statuses) != 1 {
		t.Fatalf("got %d statuses, want 1", len(statuses))
	}
	if statuses[0].Registered {
		t.Error("expected Registered=false for unknown repo")
	}
	if statuses[0].Unknown {
		t.Error("expected Unknown=false when file exists but repo not in it")
	}
}

func TestCollectStackStatus_Source(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		Server: config.Server{
			Name:         "test",
			DeployDomain: "example.com",
			ServicesDir:  dir,
		},
		Stacks: map[string]config.Stack{
			"myapp": {Repo: "nogo/myapp", Branch: "main", Domain: "myapp.example.com"},
			"mysvc": {Path: "services/mysvc", Domain: "mysvc.example.com"},
		},
	}
	c := &StatusCollector{Config: config.NewLive(cfg), DataDir: dir, Logger: slog.Default()}

	repoStatus := c.collectStackStatus(t.Context(), "myapp", cfg.Stacks["myapp"])
	if repoStatus.Source != "repo" {
		t.Errorf("repo stack Source = %q, want %q", repoStatus.Source, "repo")
	}
	if repoStatus.State != "not deployed" {
		t.Errorf("repo stack State = %q, want \"not deployed\"", repoStatus.State)
	}

	pathStatus := c.collectStackStatus(t.Context(), "mysvc", cfg.Stacks["mysvc"])
	if pathStatus.Source != "path" {
		t.Errorf("path stack Source = %q, want %q", pathStatus.Source, "path")
	}
	if pathStatus.State != "not deployed" {
		t.Errorf("path stack State = %q, want \"not deployed\"", pathStatus.State)
	}
}

func TestSaveWebhookState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "webhooks.json")

	ts := time.Date(2026, 3, 14, 10, 0, 0, 0, time.UTC)
	ws := &WebhookState{
		SyncedAt: ts,
		Repos: map[string]WebhookEntry{
			"nogo/app1": {ID: 1, Registered: true},
		},
	}

	if err := SaveWebhookState(path, ws); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var loaded WebhookState
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatal(err)
	}

	if len(loaded.Repos) != 1 {
		t.Errorf("got %d repos, want 1", len(loaded.Repos))
	}
	if loaded.Repos["nogo/app1"].ID != 1 {
		t.Error("expected nogo/app1 to have ID 1")
	}
	if !loaded.SyncedAt.Equal(ts) {
		t.Errorf("got SyncedAt=%v, want %v", loaded.SyncedAt, ts)
	}
}

func TestCollectStackStatus_DeployedRef(t *testing.T) {
	dir := t.TempDir()

	// Create deploy dir and deployed_ref file to simulate a deployed repo stack.
	deployDir := filepath.Join(dir, "myapp")
	if err := os.MkdirAll(deployDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deployDir, "deployed_ref"), []byte("main\n"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Server: config.Server{
			Name:         "test",
			DeployDomain: "example.com",
			ServicesDir:  dir,
		},
		Stacks: map[string]config.Stack{
			"myapp": {Repo: "nogo/myapp", Branch: "main", Domain: "myapp.example.com"},
			"mysvc": {Path: "services/mysvc", Domain: "mysvc.example.com"},
		},
	}
	c := &StatusCollector{Config: config.NewLive(cfg), DataDir: dir, Logger: slog.Default()}

	repoStatus := c.collectStackStatus(t.Context(), "myapp", cfg.Stacks["myapp"])
	if repoStatus.Source != "repo" {
		t.Errorf("Source = %q, want %q", repoStatus.Source, "repo")
	}
	if repoStatus.DeployedRef != "main" {
		t.Errorf("DeployedRef = %q, want %q", repoStatus.DeployedRef, "main")
	}

	// Path stack has no deploy dir → DeployedRef stays empty.
	pathStatus := c.collectStackStatus(t.Context(), "mysvc", cfg.Stacks["mysvc"])
	if pathStatus.Source != "path" {
		t.Errorf("Source = %q, want %q", pathStatus.Source, "path")
	}
	if pathStatus.DeployedRef != "" {
		t.Errorf("DeployedRef = %q, want empty for path stack", pathStatus.DeployedRef)
	}
}

func TestCollect_Empty(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		Server: config.Server{
			Name:         "test",
			DeployDomain: "example.com",
			ServicesDir:  dir,
		},
		Stacks: map[string]config.Stack{},
	}
	c := &StatusCollector{Config: config.NewLive(cfg), DataDir: dir, Logger: slog.Default()}

	status, err := c.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Stacks) != 0 {
		t.Errorf("expected no stacks, got %d", len(status.Stacks))
	}
}

func TestCollect_MixedStacksSortedByName(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		Server: config.Server{
			Name:         "test",
			DeployDomain: "example.com",
			ServicesDir:  dir,
		},
		Stacks: map[string]config.Stack{
			"zebra": {Repo: "nogo/zebra", Branch: "main", Domain: "zebra.example.com"},
			"alpha": {Path: "services/alpha", Domain: "alpha.example.com"},
			"beta":  {Repo: "nogo/beta", Branch: "main", Domain: "beta.example.com"},
		},
	}
	c := &StatusCollector{Config: config.NewLive(cfg), DataDir: dir, Logger: slog.Default()}

	status, err := c.Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Stacks) != 3 {
		t.Fatalf("expected 3 stacks, got %d", len(status.Stacks))
	}

	names := []string{status.Stacks[0].Name, status.Stacks[1].Name, status.Stacks[2].Name}
	if names[0] != "alpha" || names[1] != "beta" || names[2] != "zebra" {
		t.Errorf("stacks not sorted by name: got %v", names)
	}

	for _, s := range status.Stacks {
		switch s.Name {
		case "alpha":
			if s.Source != "path" {
				t.Errorf("alpha Source = %q, want path", s.Source)
			}
		case "beta", "zebra":
			if s.Source != "repo" {
				t.Errorf("%s Source = %q, want repo", s.Name, s.Source)
			}
		}
	}
}

func TestServicesState(t *testing.T) {
	tests := []struct {
		name      string
		states    map[string]string
		wantUp    int
		wantTotal int
		wantState string
	}{
		{"all active", map[string]string{"a": "active", "b": "active"}, 2, 2, "running"},
		{"one failed", map[string]string{"a": "active", "b": "failed"}, 1, 2, "degraded"},
		{"none active", map[string]string{"a": "inactive", "b": "failed"}, 0, 2, "stopped"},
		{"no services", nil, 0, 0, "stopped"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			up, total, state := servicesState(tt.states)
			if up != tt.wantUp || total != tt.wantTotal || state != tt.wantState {
				t.Errorf("got %d/%d %q, want %d/%d %q", up, total, state, tt.wantUp, tt.wantTotal, tt.wantState)
			}
		})
	}
}

// A quadlet stack's state comes from the helper's report of its user's
// services, not from docker: one active, one failed container is degraded.
func TestStackState_Quadlet(t *testing.T) {
	saved := quadletStates
	t.Cleanup(func() { quadletStates = saved })
	quadletStates = func(_ context.Context, stack string) (map[string]string, error) {
		if stack != "mail" {
			t.Errorf("asked for %q", stack)
		}
		return map[string]string{"mail.service": "active", "mail-web.service": "failed"}, nil
	}
	stack := config.Stack{Path: "stacks/mail", Runtime: config.RuntimeQuadlet}
	up, total, state, err := StackState(context.Background(), stack, deployer.Instance{Project: "herald-mail"}, "mail")
	if err != nil || up != 1 || total != 2 || state != "degraded" {
		t.Errorf("StackState = %d/%d %q, %v; want 1/2 degraded", up, total, state, err)
	}
}

// The daemon checks every stack each minute for months, so a check must not
// leave its connection behind.
func TestQuadletState_LeavesNoConnection(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "helper.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var open atomic.Int64
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"services":{"mail.service":"active"}}`))
		}),
		ConnState: func(_ net.Conn, s http.ConnState) {
			switch s {
			case http.StateNew:
				open.Add(1)
			case http.StateClosed:
				open.Add(-1)
			}
		},
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	saved := helperSocket
	t.Cleanup(func() { helperSocket = saved })
	helperSocket = socket

	before := runtime.NumGoroutine()
	for range 100 {
		if _, err := quadletStates(t.Context(), "mail"); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for open.Load() > 0 || runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			t.Fatalf("100 checks left %d connections and %d goroutines", open.Load(), runtime.NumGoroutine()-before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
