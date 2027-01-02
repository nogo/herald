package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newPair deploys two stacks of the same app. alpha comes first in each pass,
// so a worker that dies there has not reached web yet.
func newPair(t *testing.T, webRelease string) (f fixture, log string) {
	t.Helper()
	log = fakeDocker(t, " *'herald-alpha:'*) [ -z \"$HANG\" ] || exec sleep 60;;")
	f = newFixture(t)
	f.stack("alpha", continuous)
	f.propose("web", continuous+"release: "+webRelease+"\n")
	f.decide("approve")
	return f, log
}

// killInAlpha runs the worker as its own process and kills it, like a reboot,
// while it builds alpha.
func (f fixture) killInAlpha(log string) {
	f.t.Helper()
	put(f.t, log, "")
	c := exec.Command(os.Args[0], "drain")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // reach the hanging docker too
	c.Env = append(os.Environ(), "HANG=1", "HERALD_SERVER="+f.id, "HERALD_ORIGIN="+f.origin, "HERALD_DIR="+f.dir, "HERALD_INBOX="+f.inbox,
		"HERALD_ROUTES="+f.routes, "HERALD_PENDING="+f.reviews.Inbox, "HERALD_DECISIONS="+f.reviews.Decisions)
	if err := c.Start(); err != nil {
		f.t.Fatal(err)
	}
	defer c.Wait()
	defer syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	for end := time.Now().Add(20 * time.Second); !strings.Contains(contents(f.t, log), "herald-alpha:"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatal("the worker never built alpha")
		}
	}
}

func (f fixture) approveWeb() {
	f.t.Helper()
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 || items[0].Stack != "web" {
		f.t.Fatalf("pending: %v %+v", err, items)
	}
	if err := f.reviews.Decide(items[0], "approve"); err != nil {
		f.t.Fatal(err)
	}
}

func (f fixture) unfinished() bool {
	f.t.Helper()
	j, err := f.load()
	if err != nil {
		f.t.Fatal(err)
	}
	return j.Owed.any()
}

func TestDrain_KilledWorkerKeepsPush(t *testing.T) {
	f, log := newPair(t, "continuous")
	pushed := f.commit(f.app)
	f.event("main")
	f.killInAlpha(log)
	if !f.unfinished() {
		t.Fatal("status hides the unfinished push")
	}
	f.run("sync", "")
	if got := f.web(); got.Outcome != "deployed" || got.Version != pushed {
		t.Fatalf("lost push %s: %+v", pushed, got)
	}
	if f.unfinished() {
		t.Fatal("a finished pass still owes work")
	}
}

func TestDrain_KilledWorkerKeepsApproval(t *testing.T) {
	f, log := newPair(t, "approval")
	pushed := f.commit(f.app)
	f.run("deploy", "web")
	f.approveWeb()
	f.event("main")
	f.killInAlpha(log)
	f.run("drain", "")
	if got := f.web(); got.Outcome != "deployed" || got.Version != pushed {
		t.Fatalf("lost approval of %s: %+v", pushed, got)
	}
}

// An interrupted approval names one commit. It never covers a later one.
func TestDrain_KeptApprovalCoversOnlyItsCommit(t *testing.T) {
	f, log := newPair(t, "approval")
	f.commit(f.app)
	f.run("deploy", "web")
	f.approveWeb()
	f.event("main")
	f.killInAlpha(log)
	f.commit(f.app)
	f.run("sync", "")
	if got := f.web(); got.Outcome != "awaiting approval" || got.Version != "" {
		t.Fatalf("released an unapproved commit: %+v", got)
	}
}

// Git has accepted the push by then, so the agent saw a success.
func TestStatus_PushWhoseHookDiedHasNoRequest(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("first push %t", first), func(t *testing.T) {
			fakeDocker(t, "")
			f := newFixture(t)
			if !first {
				f.propose("web", continuous)
				f.decide("approve")
			}
			unlock := lock(t, f.server)
			f.stack("api", continuous+"release: manual\n")
			tip := f.commit(f.infra)
			c := exec.Command("git", "push", f.repo(), "HEAD:main")
			c.Dir, c.SysProcAttr = f.infra, &syscall.SysProcAttr{Setpgid: true} // reach the hook too
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			main := filepath.Join(f.repo(), "refs/heads/main")
			for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if got, _ := os.ReadFile(main); strings.TrimSpace(string(got)) == tip {
					break
				}
				if time.Now().After(end) {
					t.Fatal("Git never took the push")
				}
			}
			out := f.out.(*bytes.Buffer)
			status := func() string {
				t.Helper()
				out.Reset()
				if err := f.status(t.Context(), false); err != nil {
					t.Fatalf("status: %v\n%s", err, out)
				}
				return out.String()
			}
			// The hook may still wait for its turn, so nobody has to act yet.
			if got := status(); !strings.Contains(got, "test · working") {
				t.Errorf("while the hook waits:\n%s", got)
			}
			if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			_ = c.Wait()
			unlock()
			if got := status(); !strings.Contains(got, "test · 1 needs you") || !strings.Contains(got, "infrastructure "+short(tip)+" was pushed, but has no request\n         → sudo herald sync\n") || strings.Contains(got, "git remote add") {
				t.Errorf("after the hook died:\n%s", got)
			}
			f.run("sync", "")
			if got := status(); strings.Contains(got, "has no request") || !strings.Contains(got, "infrastructure "+short(tip)+" waits for approval") {
				t.Errorf("after sync:\n%s", got)
			}
			f.decide("reject")
			if got := status(); strings.Contains(got, "has no request") {
				t.Errorf("after the rejection:\n%s", got)
			}
		})
	}
}

func TestDown_WinsOverKeptApproval(t *testing.T) {
	f, log := newPair(t, "approval")
	f.commit(f.app)
	f.run("deploy", "web")
	f.approveWeb()
	f.event("main")
	f.killInAlpha(log)
	f.run("down", "web")
	f.run("sync", "")
	if got := f.web(); !got.Held || got.Outcome != "stopped" {
		t.Fatalf("a kept approval resumed a stopped stack: %+v", got)
	}
}

// Each build holds a full checkout of the app, so leftovers would fill the disk.
func TestBuild_RemovesWhatAKilledWorkerLeft(t *testing.T) {
	f, log := newPair(t, "continuous")
	checkouts := func() int {
		t.Helper()
		dirs, err := filepath.Glob(filepath.Join(f.dir, "build-*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(dirs)
	}
	f.commit(f.app)
	f.event("main")
	f.killInAlpha(log)
	if checkouts() != 1 {
		t.Fatalf("%d checkouts after the kill, want the one it left", checkouts())
	}
	f.run("sync", "")
	if checkouts() != 0 {
		t.Fatalf("%d checkouts left after the next build", checkouts())
	}
}

// A hung build used up the time of the whole pass, and the next pass started
// with the same stack again. The stacks after it never got their turn.
func TestDrain_HungStackDoesNotStopTheNext(t *testing.T) {
	f, _ := newPair(t, "continuous")
	t.Setenv("HANG", "1")
	f.limit = 2 * time.Second

	// The GitHub status goes out after the time of the stack is over.
	statuses := make(chan string, 16)
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var status struct{ State, Context string }
		if err := json.NewDecoder(r.Body).Decode(&status); err != nil {
			t.Error(err)
		}
		statuses <- status.Context + " " + status.State
		w.WriteHeader(http.StatusCreated)
	}))
	defer github.Close()
	f.github = github.URL
	credentials := t.TempDir()
	put(t, filepath.Join(credentials, "github"), "stand-in")
	t.Setenv("CREDENTIALS_DIRECTORY", credentials)

	pushed := f.commit(f.app)
	f.event("main")
	if err := f.locked(t.Context(), "drain", ""); err == nil {
		t.Fatal("a hung stack reported success")
	}
	j, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	if got := j.Records["alpha"]; got.Outcome != "failed" || !strings.Contains(got.Reason, "not done after") {
		t.Errorf("hung stack: %+v", got)
	}
	if got := j.Records["web"]; got.Outcome != "deployed" || got.Version != pushed {
		t.Errorf("next stack: %+v, want %s", got, pushed)
	}
	if j.Owed.any() {
		t.Error("the pass reached every stack and still owes work")
	}
	close(statuses)
	var got []string
	for status := range statuses {
		got = append(got, status)
	}
	if want := "herald/test/alpha pending, herald/test/alpha failure, herald/test/web pending, herald/test/web success"; strings.Join(got, ", ") != want {
		t.Errorf("GitHub statuses %v, want %s", got, want)
	}
}

func TestDown_HungStopEnds(t *testing.T) {
	fakeDocker(t, " *' down') exec sleep 60;;")
	f := newFixture(t)
	f.propose("web", continuous)
	f.decide("approve")
	f.limit = 300 * time.Millisecond
	if err := f.locked(t.Context(), "down", "web"); err == nil {
		t.Fatal("a hung stop reported success")
	}
	if got := f.web(); got.Outcome != "stop failed" || !got.Held {
		t.Errorf("journal: %+v", got)
	}
}

func TestLocked_StopsWaitingForAnotherOperation(t *testing.T) {
	f := newFixture(t)
	defer lock(t, f.server)()
	f.queue = 200 * time.Millisecond
	if err := f.locked(t.Context(), "sync", ""); err == nil || !strings.Contains(err.Error(), "another operation still runs") {
		t.Fatalf("err = %v", err)
	}
}

func TestDrain_ApprovedRedeploySurvivesInterruption(t *testing.T) {
	log := fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", protected)
	f.decide("approve")
	f.decide("approve")
	put(t, log, "")
	f.run("deploy", "web")
	f.run("sync", "")
	f.approveWeb()
	// Stop after the worker journals the decision and consumes its marker.
	j, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.decisions(t.Context(), &j, j.Approved); err != nil {
		t.Fatal(err)
	}
	f.run("sync", "")
	if !strings.Contains(contents(t, log), "--force-recreate") {
		t.Fatalf("lost explicit deploy:\n%s", contents(t, log))
	}
	put(t, log, "")
	f.run("deploy", "web")
	f.commit(f.app)
	f.event("main")
	f.run("drain", "")
	f.decide("approve")
	if strings.Contains(contents(t, log), "--force-recreate") {
		t.Fatal("a newer push inherited the previous request's redeploy")
	}
}
