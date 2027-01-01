package server

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestReceiverAcknowledgesOnlyQueuedWork(t *testing.T) {
	s := server{dir: t.TempDir(), inbox: t.TempDir()}
	key := []byte(t.Name())
	request := func(branch string, tamper bool) int {
		body := fmt.Sprintf(`{"ref":"refs/heads/%s","repository":{"full_name":"demo/web"}}`, branch)
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(body))
		if tamper {
			body += " "
		}
		var wire bytes.Buffer
		fmt.Fprintf(&wire, "POST /webhook HTTP/1.1\r\nHost: example.invalid\r\nContent-Length: %d\r\nX-GitHub-Event: push\r\nX-Hub-Signature-256: sha256=%x\r\n\r\n%s", len(body), mac.Sum(nil), body)
		if err := s.respond(&wire, key); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(&wire), nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := request("main", true); code != 403 {
		t.Fatalf("tampered: %d", code)
	}
	if code := request("main", false); code != 202 {
		t.Fatalf("valid: %d", code)
	}
	for i := 1; i < maxEvents; i++ {
		if err := os.Mkdir(s.inbox+"/"+fmt.Sprintf("%064x", i), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if code := request("next", false); code != 503 {
		t.Fatalf("full inbox: %d", code)
	}
	if code := request("main", false); code != 202 {
		t.Fatalf("duplicate: %d", code)
	}
	var j journal
	err := s.takeEvents(&j)
	if events := j.Owed.Events; err != nil || len(events) != maxEvents || !events[eventKey("demo/web", "main")] {
		t.Fatalf("drained %d: %v", len(events), err)
	}
	if code := request("next", false); code != 202 {
		t.Fatalf("drained inbox: %d", code)
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPublicStatusContainsOnlyOutcomeAndContext(t *testing.T) {
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	s := server{id: "lab", github: "https://api.github.com"}
	sha := strings.Repeat("a", 40)
	http.DefaultTransport = transport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "POST" || req.URL.String() != "https://api.github.com/repos/demo/web/statuses/"+sha {
			t.Fatal(req.URL)
		}
		var payload map[string]string
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload) != 2 || payload["context"] != "herald/lab/web" || payload["state"] != "failure" {
			t.Fatal(payload)
		}
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if err := s.post(t.Context(), "", "demo/web", "web", sha, "failure"); err != nil {
		t.Fatal(err)
	}
}

func TestRelease_SupersededStatusNamesOriginalCommit(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.github = "https://example.invalid"
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var states []string
	http.DefaultTransport = transport(func(req *http.Request) (*http.Response, error) {
		var payload map[string]string
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload["context"] != "herald/test/web" {
			t.Fatal(payload)
		}
		states = append(states, req.URL.Path+" "+payload["state"])
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	dir := t.TempDir()
	put(t, dir+"/github", "")
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	f.propose("web", protected)
	f.decide("approve")
	first := git(t, f.app, true, "rev-parse", "HEAD")
	f.run("sync", "")
	second := f.commit(f.app)
	f.event("main")
	f.run("drain", "")
	f.approveWeb()
	third := f.commit(f.app)
	f.run("drain", "")
	f.decide("approve")
	fourth := f.commit(f.app)
	f.event("main")
	f.run("drain", "")
	f.propose("web", "runtime: compose\nrepo: demo/new\nbranch: main\nrelease: manual\n")
	j, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reviews.Decide(j.Pending[""], "approve"); err != nil {
		t.Fatal(err)
	}
	f.run("drain", "")
	const prefix = "/repos/demo/app/statuses/"
	want := []string{
		first + " pending", first + " failure",
		second + " pending", second + " failure",
		third + " pending", third + " pending", third + " success",
		fourth + " pending", fourth + " failure",
	}
	if got := strings.Join(states, "\n"); got != prefix+strings.Join(want, "\n"+prefix) {
		t.Fatalf("unexpected status updates:\n%s", got)
	}
}
