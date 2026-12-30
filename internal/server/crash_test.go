package server

import (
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
	put(t, filepath.Join(f.infra, "stacks/alpha/compose.yml"), "services:\n  app:\n    image: '@IMAGE@'\n")
	f.propose(`{"server":"test","stacks":{
		"alpha":{"runtime":"compose","repo":"demo/app","branch":"main"},
		"web":{"runtime":"compose","repo":"demo/app","branch":"main","release":"` + webRelease + `"}}}`)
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
