package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/approval"
	"github.com/nogo/herald/internal/helper"
)

// Installed hooks and the worker run this executable in a fresh process, just
// as on a server.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "check-push" || os.Args[1] == "receive" || os.Args[1] == "drain") {
		if err := Run(context.Background(), os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// The race detector sleeps for a second at each exit, and every push starts
	// two hooks. This process has read its own setting already.
	os.Setenv("GORACE", "atexit_sleep_ms=0")
	os.Exit(m.Run())
}

func put(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0700); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, ok bool, args ...string) string {
	t.Helper()
	c := exec.CommandContext(t.Context(), "git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if (err == nil) != ok {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestInfrastructureAndAppRefresh(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(base, ".gitconfig"))

	t.Setenv("PATH", filepath.Join(base, "bin")+":"+os.Getenv("PATH"))
	log := filepath.Join(base, "calls")
	t.Setenv("CALLS", log)
	for _, bin := range []string{"docker", "podman", "systemctl"} {
		put(t, filepath.Join(base, "bin", bin), `#!/bin/sh
echo "$0 $*" >>"$CALLS"
case "$*" in
`+composeReplies+`
 *'build '*) test -f "$4/Dockerfile" && test ! -e "$4/.git" && test ! -f "$HOME/fail" || exit 1;;
esac
`)
	}

	put(t, filepath.Join(base, ".gitconfig"), fmt.Sprintf(`[user]
 name = Operator
 email = operator@example.invalid
[url "file://%s/app"]
 insteadOf = git@github.com:demo/app.git
`, base))
	var out bytes.Buffer
	s := server{dir: filepath.Join(base, "data"), origin: "https://review.example.com", helperSocket: filepath.Join(base, "helper.sock"), reviews: approval.Paths{Inbox: filepath.Join(base, "pending.json"), Decisions: filepath.Join(base, "decisions")}, inbox: filepath.Join(base, "inbox"), id: "test", out: &out, limit: time.Minute, queue: time.Minute}
	if err := os.Mkdir(s.inbox, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.reviews.Decisions, 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", s.helperSocket)
	if err != nil {
		t.Fatal(err)
	}
	handlers := http.NewServeMux()
	handlers.HandleFunc("POST "+helper.OpNativeBinary, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != "test executable" {
			t.Error("wrong native binary")
		}
		fmt.Fprint(w, `{"sha256":"test"}`)
	})
	for _, path := range []string{helper.OpQuadletPrepare, helper.OpQuadletApply, helper.OpNativeApply} {
		handlers.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") })
	}
	srv := http.Server{Handler: handlers}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	pending := func() approval.Request {
		items, err := s.reviews.List()
		if err != nil || len(items) != 1 {
			t.Fatalf("pending: %v %+v", err, items)
		}
		return items[0]
	}
	decide := func(action string) {
		if err := s.reviews.Decide(pending(), action); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.init(t.Context()); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(base, "app")
	infra := filepath.Join(base, "infra")
	for _, dir := range []string{app, infra} {
		git(t, base, true, "init", "-b", "main", dir)
	}
	commit := func(dir, msg string) string {
		git(t, dir, true, "add", ".")
		args := []string{"commit", "--allow-empty", "-m", msg}
		git(t, dir, true, args...)
		return git(t, dir, true, "rev-parse", "HEAD")
	}
	put(t, filepath.Join(app, "Dockerfile"), "FROM scratch\n")
	first := commit(app, "app")
	put(t, filepath.Join(infra, "stacks/web/stack.yml"), "runtime: compose\nrepo: demo/app\nbranch: main\n")
	put(t, filepath.Join(infra, "stacks/job/stack.yml"), "runtime: native\n")
	put(t, filepath.Join(infra, "stacks/cache/stack.json"), `{"runtime": "quadlet"}`)
	put(t, filepath.Join(infra, "stacks/web/compose.yml"), "services:\n  app:\n    image: '@IMAGE@'\n")
	put(t, filepath.Join(infra, "stacks/job/app"), "test executable")
	put(t, filepath.Join(infra, "stacks/cache/app.container"), "[Container]\nImage=localhost/cache\nNetwork=cache.network\n")
	push := func(ok bool) string { return git(t, infra, ok, "push", s.repo(), "main") }
	put(t, filepath.Join(infra, "stacks/web/compose.yml"), "services: {}")
	commit(infra, "missing image placeholder")
	if !strings.Contains(push(false), "@IMAGE@") {
		t.Fatal("missing image placeholder accepted")
	}
	put(t, filepath.Join(infra, "stacks/web/compose.yml"), "services:\n  app:\n    image: '@IMAGE@'\n# "+strings.Repeat("x", 193<<10))
	commit(infra, "too large for review")
	if !strings.Contains(push(false), "split the push") {
		t.Fatal("unreviewable push succeeded")
	}
	put(t, filepath.Join(infra, "stacks/web/compose.yml"), "services:\n  app:\n    image: '@IMAGE@'\n")
	approved := commit(infra, "agent proposal")
	receipt := push(true)
	if !strings.Contains(receipt, "infrastructure "+short(approved)+" waits for approval") || !strings.Contains(receipt, "→ https://review.example.com/#") {
		t.Fatal(receipt)
	}
	if err := s.locked(t.Context(), "deploy", "web"); err == nil {
		t.Fatal("manual deploy bypassed first approval")
	}
	if err := s.locked(t.Context(), "sync", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("push or sync started a runtime")
	}
	stale := pending()
	if stale.Revision != approved || !strings.Contains(stale.Detail, "@IMAGE@") {
		t.Fatal("review lacks exact revision or diff")
	}
	decide("approve")
	commit(infra, "another push")
	push(true)
	if err := s.locked(t.Context(), "drain", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("old approval authorized a newer push")
	}
	decide("approve")
	if err := s.locked(t.Context(), "drain", ""); err != nil {
		t.Fatal(err)
	}
	receipt = out.String()
	for _, want := range []string{"  web     deployed " + short(first), "  job     deployed", "  cache   deployed"} {
		if !strings.Contains(receipt, want) {
			t.Fatalf("missing %q in %s", want, receipt)
		}
	}
	if err := s.locked(t.Context(), "sync", ""); err != nil || strings.Count(out.String(), "unchanged") != 3 {
		t.Fatalf("repeat: %v %s", err, out.String())
	}
	if err := s.locked(t.Context(), "deploy", "web"); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(app, "compose.yml"), "untrusted app settings")
	second := commit(app, "app update")
	event := func(branch string) {
		body := `{"ref":"refs/heads/` + branch + `","repository":{"full_name":"demo/app"}}`
		req := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
		key := []byte(t.Name())
		req.Header.Set("X-GitHub-Event", "push")
		if got := s.accept(req, key); got != 403 {
			t.Fatalf("unsigned event: %d", got)
		}
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(body))
		req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
		if got := s.accept(req, key); got != 202 {
			t.Fatalf("event: %d", got)
		}
	}
	version := func(want string) {
		j, err := s.load()
		if err != nil || j.Records["web"].Version != want {
			t.Fatalf("journal: %v %+v", err, j)
		}
	}
	drain := func() {
		if err := s.locked(t.Context(), "drain", ""); err != nil {
			t.Fatal(err)
		}
	}
	event("other")
	drain()
	version(first)
	event("main")
	event("main")
	put(t, filepath.Join(base, "fail"), "")
	if err := s.locked(t.Context(), "drain", ""); err == nil {
		t.Fatal("failed build reported success")
	}
	version(first)
	if err := os.Remove(filepath.Join(base, "fail")); err != nil {
		t.Fatal(err)
	}
	event("main")
	drain()
	version(second)
	files, err := filepath.Glob(filepath.Join(s.dir, "compose/web/*/compose.yml"))
	if err != nil || len(files) != 1 {
		t.Fatalf("compose files: %v %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil || !strings.Contains(string(data), "localhost/herald-web:"+second) {
		t.Fatalf("approved compose file: %v %s", err, data)
	}
	before, _ := os.ReadFile(log)
	event("main")
	drain()
	after, _ := os.ReadFile(log)
	if !bytes.Equal(before, after) {
		t.Fatal("duplicate delivery restarted workload")
	}
	if err := s.locked(t.Context(), "down", "web"); err != nil {
		t.Fatal(err)
	}
	third := commit(app, "third")
	event("main")
	drain()
	version(second)
	if err := s.locked(t.Context(), "deploy", "web"); err != nil {
		t.Fatal(err)
	}
	version(third)
	for _, name := range []string{"job", "cache"} {
		if err := os.RemoveAll(filepath.Join(infra, "stacks", name)); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(infra, "stacks/web/stack.yml"), "runtime: compose\nrepo: demo/app\nbranch: main\nrelease: approval\n")
	commit(infra, "protect app releases")
	push(true)
	decide("approve")
	drain()
	if pending().Revision != third {
		t.Fatal("new approval policy ignored")
	}
	decide("approve")
	drain()
	fourth := commit(app, "requires approval")
	event("main")
	drain()
	version(third)
	if pending().Revision != fourth {
		t.Fatal("wrong app revision")
	}
	if err := s.locked(t.Context(), "deploy", "web"); err != nil {
		t.Fatal(err)
	}
	version(third)
	decide("approve")
	fifth := commit(app, "newer than decision")
	drain()
	version(third)
	if pending().Revision != fifth {
		t.Fatal("new branch head needs its own decision")
	}
	decide("reject")
	drain()
	version(third)
	if err := s.locked(t.Context(), "deploy", "web"); err != nil {
		t.Fatal(err)
	}
	decide("approve")
	drain()
	version(fifth)
	sixth := commit(app, "new candidate")
	event("main")
	drain()
	decide("approve")
	drain()
	version(sixth)
	commit(infra, "rejected proposal")
	push(true)
	decide("reject")
	drain()
	if err := s.locked(t.Context(), "sync", ""); err != nil {
		t.Fatal(err)
	}
	if items, err := s.reviews.List(); err != nil || len(items) != 0 {
		t.Fatal("sync reopened rejected infrastructure")
	}

	put(t, filepath.Join(infra, "stacks/web/stack.yml"), "runtime: compose\nrepo: demo/app\nbranch: main\nrelease: manual\n")
	commit(infra, "manual releases")
	push(true)
	decide("approve")
	drain()
	seventh := commit(app, "manual release")
	event("main")
	drain()
	version(sixth)
	if err := s.locked(t.Context(), "deploy", "web"); err != nil {
		t.Fatal(err)
	}
	version(seventh)

	git(t, app, true, "tag", "v1.9.0")
	eighth := commit(app, "stable")
	git(t, app, true, "tag", "v1.10.0")
	commit(app, "preview")
	git(t, app, true, "tag", "v2.0.0-rc1")
	put(t, filepath.Join(infra, "stacks/web/stack.yml"), "runtime: compose\nrepo: demo/app\nrelease: tagged\n")
	commit(infra, "stable releases")
	push(true)
	decide("approve")
	drain()
	version(eighth)
	if got := git(t, infra, false, "push", "--force", s.repo(), approved+":main"); !strings.Contains(got, "fast-forward") {
		t.Fatal(got)
	}
}

func TestServerExample(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	git(t, dir, true, "init", "-b", "main")
	if err := os.CopyFS(dir, os.DirFS("../../examples/server")); err != nil {
		t.Fatal(err)
	}
	git(t, dir, true, "add", ".")
	git(t, dir, true, "-c", "user.name=Operator", "-c", "user.email=operator@example.invalid", "commit", "-m", "example")
	head := git(t, dir, true, "rev-parse", "HEAD")
	if err := os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, "server.git")); err != nil {
		t.Fatal(err)
	}
	s := server{id: "lab", dir: dir, origin: "https://review.example.com"}
	stacks, err := s.verify(t.Context(), head)
	if err != nil || stacks["web"].Release != "approval" {
		t.Fatalf("example: %v", err)
	}
	if err := s.checkFiles(t.Context(), stacks); err != nil {
		t.Fatal(err)
	}
}
