package webhook_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/webhook"
)

// The public listener sits behind Caddy, which connects from loopback in
// Quadlet mode: /sync must not exist there at all, whatever the peer.
func TestHandler_NoSyncRoute(t *testing.T) {
	called := make(chan struct{}, 1)
	s := &webhook.Server{OnIaCPush: func() { called <- struct{}{} }}
	req := httptest.NewRequest(http.MethodPost, "/sync", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	select {
	case <-called:
		t.Fatal("public /sync started maintenance")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestControlHandler_Sync(t *testing.T) {
	called := make(chan struct{}, 1)
	s := &webhook.Server{OnIaCPush: func() { called <- struct{}{} }}
	req := httptest.NewRequest(http.MethodPost, "/sync", nil)
	w := httptest.NewRecorder()
	s.ControlHandler().ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("maintenance callback not called")
	}
}

func TestListenControl(t *testing.T) {
	path := filepath.Join(t.TempDir(), "herald.sock")
	first, err := webhook.ListenControl(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("socket mode = %#o, want 0600", perm)
	}
	// A daemon killed without shutdown leaves its socket behind; the next
	// start replaces it. SetUnlinkOnClose(false) stands in for the crash.
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	first.Close()
	second, err := webhook.ListenControl(path)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	second.Close()
}

func TestListenControl_RefusesOtherFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "herald.sock")
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := webhook.ListenControl(path); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("err = %v, want refusal", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "keep" {
		t.Fatal("ListenControl removed a regular file")
	}
}

func TestWebhookWithoutSecretRejected(t *testing.T) {
	s := newServer()
	s.Secret = ""
	mac := hmac.New(sha256.New, nil)
	mac.Write([]byte(`{}`))
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if w := post(s.Handler(), "/webhook", []byte(`{}`), map[string]string{"X-Hub-Signature-256": signature}); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
}
