package cmd

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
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
	for _, code := range []int{http.StatusAccepted, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			dir := t.TempDir()
			serveControl(t, dir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/sync" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(code)
				w.Write([]byte("test diagnostic"))
			}))
			// A proxy must never be used for the socket.
			t.Setenv("HTTP_PROXY", "http://192.0.2.1:1")
			err := signalSync(context.Background(), config.DataDir(dir).ControlSocket())
			if code == http.StatusAccepted && err != nil {
				t.Fatal(err)
			}
			if code != http.StatusAccepted && (err == nil || !strings.Contains(err.Error(), "test diagnostic")) {
				t.Fatalf("error = %v, want rejection diagnostic", err)
			}
		})
	}
}

func TestSignalSync_DaemonNotRunning(t *testing.T) {
	err := signalSync(context.Background(), filepath.Join(t.TempDir(), "herald.sock"))
	if err == nil || !strings.Contains(err.Error(), "herald serve") {
		t.Fatalf("error = %v, want actionable connection failure", err)
	}
}

func TestSignal_UsesDataDirSocket(t *testing.T) {
	signalled := make(chan struct{}, 1)
	dataDir := t.TempDir()
	serveControl(t, dataDir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalled <- struct{}{}
		w.WriteHeader(http.StatusAccepted)
	}))
	if err := os.MkdirAll(filepath.Join(dataDir, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}

	if out, err := heraldProcess(t, "signal", "--data-dir", dataDir).CombinedOutput(); err != nil {
		t.Fatalf("herald signal: %v: %s", err, out)
	}
	select {
	case <-signalled:
	default:
		t.Fatal("daemon on the data dir's control socket was not signalled")
	}
}
