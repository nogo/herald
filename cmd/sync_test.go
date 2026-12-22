package cmd

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/maintenance"
	"github.com/nogo/herald/internal/webhook"
)

// serveControl serves h on the control socket of dataDir until the test ends.
func serveControl(t *testing.T, dataDir string, h http.Handler) {
	t.Helper()
	ln, err := webhook.ListenControl(config.DataDir(dataDir).ControlSocket())
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln) //nolint:errcheck // ends with Close
	t.Cleanup(func() { srv.Close() })
}

func TestSignalSync(t *testing.T) {
	reply := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/sync" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(code)
			w.Write([]byte(body))
		}
	}
	// A proxy must never be used for the socket.
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:1")

	t.Run("returns the receipt", func(t *testing.T) {
		dir := t.TempDir()
		serveControl(t, dir, reply(http.StatusOK, `{"commit":"abc","outcome":"success"}`))
		rc, err := signalSync(t.Context(), config.DataDir(dir).ControlSocket())
		if err != nil || rc.Commit != "abc" || rc.Outcome != maintenance.OutcomeSuccess {
			t.Fatalf("receipt = %+v, %v", rc, err)
		}
	})
	t.Run("a refusal carries the daemon's reason", func(t *testing.T) {
		dir := t.TempDir()
		serveControl(t, dir, reply(http.StatusServiceUnavailable, `{"error":"test diagnostic"}`))
		_, err := signalSync(t.Context(), config.DataDir(dir).ControlSocket())
		if err == nil || !strings.Contains(err.Error(), "test diagnostic") {
			t.Fatalf("error = %v, want the daemon's diagnostic", err)
		}
	})
}

func TestSignalSync_DaemonNotRunning(t *testing.T) {
	_, err := signalSync(t.Context(), filepath.Join(t.TempDir(), "herald.sock"))
	if err == nil || !strings.Contains(err.Error(), "herald serve") {
		t.Fatalf("error = %v, want actionable connection failure", err)
	}
}

func TestSync_UsesDataDirSocket(t *testing.T) {
	signalled := make(chan struct{}, 1)
	dataDir := t.TempDir()
	serveControl(t, dataDir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalled <- struct{}{}
		w.Write([]byte(`{"outcome":"success"}`))
	}))
	if err := os.MkdirAll(filepath.Join(dataDir, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Hooks from before 6.0 call signal.
	for _, name := range []string{"sync", "signal"} {
		if out, err := heraldProcess(t, name, "--data-dir", dataDir).CombinedOutput(); err != nil {
			t.Fatalf("herald %s: %v: %s", name, err, out)
		}
		select {
		case <-signalled:
		default:
			t.Fatalf("herald %s did not reach the daemon on the data dir's control socket", name)
		}
	}
}
