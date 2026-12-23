package cmd

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/status"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWebhooksSyncRemovesStaleHooks(t *testing.T) {
	oldDir, oldCfg, oldTransport := dataDir, Cfg, http.DefaultTransport
	t.Cleanup(func() { dataDir, Cfg, http.DefaultTransport = oldDir, oldCfg, oldTransport })
	dataDir = t.TempDir()
	Cfg = &config.Config{
		Server: config.Server{GithubToken: "t", DeployDomain: "deploy.example.com"},
		Stacks: map[string]config.Stack{"app": {Repo: "nogo/app", Branch: "main"}},
	}
	store := openStore(dataDir)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.Set("herald/webhook_secret", "s"); err != nil {
		t.Fatal(err)
	}
	path := status.WebhookStatePath(dataDir)
	if err := status.SaveWebhookState(path, status.NewWebhookState(map[string]int64{"nogo/app": 1, "nogo/old": 7})); err != nil {
		t.Fatal(err)
	}

	var deleted []string
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		code, body := http.StatusOK, `[{"id":1,"active":true,"config":{"url":"https://deploy.example.com/webhook"}}]`
		if r.Method == http.MethodDelete {
			deleted = append(deleted, r.URL.Path)
			code, body = http.StatusNoContent, ""
		}
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})

	var out bytes.Buffer
	webhooksSyncCmd.SetOut(&out)
	t.Cleanup(func() { webhooksSyncCmd.SetOut(nil) })
	if err := webhooksSyncCmd.RunE(webhooksSyncCmd, nil); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0] != "/repos/nogo/old/hooks/7" {
		t.Errorf("deleted hooks = %v, want only nogo/old's 7", deleted)
	}
	if !strings.Contains(out.String(), "nogo/old") {
		t.Errorf("output does not name the removed hook:\n%s", out.String())
	}
	state, err := status.LoadWebhookState(path)
	if err != nil {
		t.Fatal(err)
	}
	if ids := state.IDs(); len(ids) != 1 || ids["nogo/app"] != 1 {
		t.Errorf("remembered hooks = %v, want only nogo/app", ids)
	}
}
