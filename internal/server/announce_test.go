package server

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nogo/herald/internal/approval"
)

const (
	oldSHA = "77ac01d2e3f405162738495a6b7c8d9e0f1a2b3c"
	newSHA = "9e01b7c4d5e6f708192a3b4c5d6e7f8091a2b3c4"
)

// screen writes the journal and returns what status prints for it.
func screen(t *testing.T, change func(*server, *journal)) (string, error) {
	t.Helper()
	var out bytes.Buffer
	s := server{dir: t.TempDir(), id: "lab", origin: "https://review.example.com", out: &out}
	j, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	j.Approved = oldSHA
	change(&s, &j)
	if err := s.write(j); err != nil {
		t.Fatal(err)
	}
	err = s.status(t.Context(), true)
	return out.String(), err
}

func TestStatus_SaysWhatHappenedWhyAndWhatNext(t *testing.T) {
	past := time.Now().Add(-14*time.Minute - time.Second)
	request := func(kind, stack string, left time.Duration) approval.Request {
		return approval.Request{ID: "ID1", Kind: kind, Stack: stack, Revision: newSHA, Expires: time.Now().Add(left + time.Second)}
	}
	for name, tc := range map[string]struct {
		change func(*server, *journal)
		want   []string
		failed bool
	}{
		"healthy": {func(_ *server, j *journal) {
			j.Records["web"] = record{Outcome: "deployed", Version: newSHA, At: past}
		}, []string{"lab · all quiet\ninfrastructure 77ac01d\n", "  web   deployed 9e01b7c 14 min ago\n"}, false},
		"journal without times": {func(_ *server, j *journal) {
			j.Records["web"] = record{Outcome: "deployed", Version: newSHA}
		}, []string{"  web   deployed 9e01b7c\n"}, false},
		"image digest": {func(_ *server, j *journal) {
			j.Records["web"] = record{Outcome: "deployed", Version: "registry.example.com/app@sha256:c0ffee11"}
		}, []string{"  web   deployed c0ffee1\n"}, false},
		"failure with app output on the server": {func(_ *server, j *journal) {
			r := record{Runtime: "compose", Version: oldSHA}
			r.result("failed", composeError("a service stopped after the start", "web"))
			r.At = past
			j.Records["web"] = r
		}, []string{"lab · 1 needs you\n", "failed 14 min ago: a service stopped after the start\n        last good 77ac01d\n        → sudo docker compose -p herald-web logs\n        → sudo herald deploy web\n"}, true},
		"failure before the start": {func(_ *server, j *journal) {
			r := record{}
			r.result("failed", errors.New("cannot find branch main on GitHub"))
			j.Records["web"] = r
		}, []string{"failed just now: cannot find branch main on GitHub\n        → sudo herald deploy web\n"}, true},
		"infrastructure request": {func(_ *server, j *journal) {
			j.Pending[""] = request(infrastructure, "lab", 21*time.Hour)
		}, []string{"infrastructure 9e01b7c waits for approval, 21 h left\n        → https://review.example.com/#ID1\n"}, false},
		"local infrastructure request": {func(s *server, j *journal) {
			s.origin = "local"
			j.Pending[""] = request(infrastructure, "lab", 21*time.Hour)
		}, []string{"→ sudo herald approve 9e01b7c4d5e6\n"}, false},
		"release request replaces the record": {func(_ *server, j *journal) {
			j.Pending["web"] = request("Application release", "web", 30*time.Minute)
			j.Records["web"] = record{Outcome: "awaiting approval"}
		}, []string{"1 needs you", "release 9e01b7c waits for approval, 30 min left"}, false},
		"expired request": {func(_ *server, j *journal) {
			j.Pending["web"] = request("Application release", "web", -time.Hour)
		}, []string{"release 9e01b7c expired without a decision\n        → sudo herald deploy web\n"}, false},
		"worker died": {func(_ *server, j *journal) {
			j.Owed.All = true
			j.Records["web"] = record{Outcome: "pending"}
		}, []string{"2 need you", "the worker stopped before it reached every stack\n        → sudo herald sync\n", "deploy was interrupted\n        → sudo herald deploy web\n"}, true},
		"held": {func(_ *server, j *journal) {
			j.Records["web"] = record{Outcome: "stopped", Held: true}
		}, []string{"all quiet", "stopped, sudo herald deploy web resumes it"}, false},
		"stop failed": {func(_ *server, j *journal) {
			j.Records["web"] = record{Outcome: "stop failed", Reason: "compose down failed", Held: true}
		}, []string{"could not be stopped: compose down failed\n        → sudo herald down web\n"}, true},
		"fresh server": {func(_ *server, j *journal) {
			j.Approved = ""
		}, []string{"lab · waiting for a push\nnothing approved yet\n", "→ git remote add lab herald@review.example.com:/", "→ git push lab main"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := screen(t, tc.change)
			if shown := new(Shown); errors.As(err, shown) != tc.failed || (err != nil) != tc.failed {
				t.Errorf("err = %v, want a failure %v", err, tc.failed)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in\n%s", want, got)
				}
			}
			if strings.Contains(got, "\033") || strings.Contains(got, trumpet[0]) {
				t.Errorf("drawing or color outside a terminal:\n%s", got)
			}
		})
	}
}

// The worker holds the lock while it deploys. That is not a failure.
func TestStatus_ActiveWorkerIsNotInterrupted(t *testing.T) {
	f := newFixture(t)
	f.id = "lab"
	j, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	j.Approved, j.Owed.All = oldSHA, true
	j.Records["web"] = record{Outcome: "pending"}
	if err := f.write(j); err != nil {
		t.Fatal(err)
	}
	unlock := lock(t, f.server)
	out := f.out.(*bytes.Buffer)
	out.Reset()
	if err := f.status(t.Context(), false); err != nil || !strings.Contains(out.String(), "lab · working") || !strings.Contains(out.String(), "web   deploying") {
		t.Fatalf("busy worker: %v\n%s", err, out)
	}
	unlock()
	out.Reset()
	if err := f.status(t.Context(), false); err == nil || !strings.Contains(out.String(), "deploy was interrupted") {
		t.Fatalf("dead worker: %v\n%s", err, out)
	}
}

func TestStatus_TerminalShowsTrumpetAndNoColorKeepsIt(t *testing.T) {
	for _, color := range []bool{true, false} {
		got, _ := screen(t, func(s *server, j *journal) {
			s.terminal, s.color = true, color
			j.Records["web"] = record{Outcome: "failed"}
		})
		if !strings.Contains(got, trumpet[0]) || strings.Contains(got, "\033") != color {
			t.Errorf("color %v:\n%s", color, got)
		}
	}
}

// A reason may quote other programs, and root's terminal prints it.
func TestResult_ReasonCannotControlATerminal(t *testing.T) {
	var r record
	r.result("failed", errors.New("bad\x1b]52;c;AAAA\x07 \u202e"+strings.Repeat("ü", maxReason)))
	if strings.ContainsAny(r.Reason, "\x1b\x07\u202e") || !strings.Contains(r.Reason, "<U+001B>") {
		t.Errorf("control characters kept: %q", r.Reason[:60])
	}
	if len(r.Reason) > maxReason || !utf8.ValidString(r.Reason) {
		t.Errorf("reason has %d bytes, valid %v", len(r.Reason), utf8.ValidString(r.Reason))
	}
}

func TestDeploy_FailureExplainsItselfUntilTheNextSuccess(t *testing.T) {
	fakeDocker(t, " *' up '*) test ! -f \"$HOME/fail\" || exit 1;;")
	f := newFixture(t)
	out := f.out.(*bytes.Buffer)
	f.propose("web", continuous)
	f.decide("approve")
	first := f.web().Version

	marker := filepath.Join(filepath.Dir(f.app), "fail")
	put(t, marker, "")
	second := f.commit(f.app)
	out.Reset()
	err := f.locked(t.Context(), "deploy", "web")
	if shown := new(Shown); !errors.As(err, shown) {
		t.Fatalf("err = %v, want one that the output explains", err)
	}
	for _, want := range []string{"deploying " + short(second), "building the image", "failed just now: compose up failed\n", "last good " + short(first), "→ sudo docker compose -p herald-web logs", "→ sudo herald deploy web"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if got := f.web(); !strings.Contains(got.Reason, "compose up failed") || time.Since(got.At) > time.Minute {
		t.Errorf("journal: %+v", got)
	}

	remove(t, marker)
	out.Reset()
	f.run("deploy", "web")
	if got := f.web(); got.Reason != "" || got.Outcome != "deployed" || !strings.Contains(out.String(), "deployed "+short(second)+" in ") {
		t.Errorf("after the fix: %+v\n%s", got, out)
	}
}

func TestDeploy_UnknownStackNamesTheKnownOnes(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", protected)
	f.decide("approve")
	for _, operation := range []string{"deploy", "down"} {
		if err := f.locked(t.Context(), operation, "wbe"); err == nil || !strings.Contains(err.Error(), "this server has web") {
			t.Errorf("%s: %v", operation, err)
		}
	}
}

func TestStatus_ManualStackAsksForItsFirstDeploy(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", strings.Replace(protected, "release: approval", "release: manual", 1))
	f.decide("approve")
	out := f.out.(*bytes.Buffer)
	out.Reset()
	if err := f.status(t.Context(), false); err != nil || !strings.Contains(out.String(), "1 needs you") || !strings.Contains(out.String(), "never deployed\n        → sudo herald deploy web\n") {
		t.Fatalf("before: %v\n%s", err, out)
	}
	f.run("deploy", "web")
	out.Reset()
	if err := f.status(t.Context(), false); err != nil || !strings.Contains(out.String(), "all quiet") {
		t.Fatalf("after: %v\n%s", err, out)
	}
}

// Nothing else would tell the operator that an approved change is not live.
func TestStatus_ManualStackAsksToDeployAnApprovedChange(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	manual := strings.Replace(protected, "release: approval", "release: manual", 1)
	f.propose("web", manual)
	f.decide("approve")
	f.run("deploy", "web")
	f.propose("web", manual+"# changed\n")
	f.decide("approve")
	out := f.out.(*bytes.Buffer)
	out.Reset()
	if err := f.status(t.Context(), false); err != nil || !strings.Contains(out.String(), "1 needs you") || !strings.Contains(out.String(), "just now, an approved change waits\n") || !strings.Contains(out.String(), "→ sudo herald deploy web\n") {
		t.Fatalf("before: %v\n%s", err, out)
	}
	f.run("deploy", "web")
	out.Reset()
	if err := f.status(t.Context(), false); err != nil || !strings.Contains(out.String(), "all quiet") {
		t.Fatalf("after: %v\n%s", err, out)
	}
}

// Nothing would stop what the old runtime started.
func TestCheckPush_RefusesAnotherRuntime(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", continuous)
	f.decide("approve")
	put(t, filepath.Join(f.infra, "stacks/web/app"), "x")
	f.stack("web", "runtime: native\n")
	if got := f.push(false); !strings.Contains(got, "stacks/web: it was deployed with compose, use a new name to change the runtime") {
		t.Fatalf("answer: %s", got)
	}
}

// The first deploy may end after the push that changes the runtime was checked.
func TestDeploy_AnotherRuntimeShowsAsFailed(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", continuous)
	f.decide("approve")
	j, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	r := j.Records["web"]
	r.Runtime = "quadlet"
	j.Records["web"] = r
	if err := f.write(j); err != nil {
		t.Fatal(err)
	}
	if err := f.locked(t.Context(), "deploy", "web"); err == nil {
		t.Fatal("deployed over another runtime")
	}
	if got := f.web(); got.Outcome != "failed" || got.Runtime != "quadlet" || got.Version != r.Version {
		t.Fatalf("record %+v, want a failure that still knows what runs", got)
	}
	out := f.out.(*bytes.Buffer)
	out.Reset()
	if err := f.status(t.Context(), false); err == nil || !strings.Contains(out.String(), "failed just now: it was deployed with quadlet, use a new name") {
		t.Fatalf("status: %v\n%s", err, out)
	}
}

func TestSync_KeepsTheTimeOfARejection(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", protected)
	f.decide("approve") // infrastructure
	f.decide("reject")  // release
	rejected := f.web()
	f.run("sync", "")
	if got := f.web(); got.Outcome != "rejected" || rejected.At.IsZero() || !got.At.Equal(rejected.At) {
		t.Fatalf("after sync %+v, want the decision of %v", got, rejected.At)
	}
}

// deploy answers "there is no stack" for a stack that left the infrastructure.
func TestStatus_StackThatIsGone(t *testing.T) {
	for name, tc := range map[string]struct {
		record record
		want   string
		down   bool
		failed bool
	}{
		"runs":             {record{Outcome: "deployed", Version: newSHA}, "deployed 9e01b7c, no longer in the infrastructure", true, false},
		"stopped":          {record{Outcome: "stopped", Held: true}, "stopped, no longer in the infrastructure", false, false},
		"failed":           {record{Outcome: "failed", Reason: "boom"}, "failed: boom", true, true},
		"could not stop":   {record{Outcome: "stop failed", Held: true}, "could not be stopped", true, true},
		"interrupted":      {record{Outcome: "pending"}, "deploy was interrupted", true, true},
		"old version runs": {record{Outcome: "rejected", Version: newSHA}, "no longer in the infrastructure", true, false},
		"closed request":   {record{Outcome: "approval superseded", Version: newSHA}, "no longer in the infrastructure", true, false},
		"never released":   {record{Outcome: "approval superseded"}, "no longer in the infrastructure", false, false},
		"held release":     {record{Outcome: "approval expired", Version: newSHA, Held: true}, "no longer in the infrastructure", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			fakeDocker(t, "")
			f := newFixture(t)
			f.propose("web", continuous)
			f.decide("approve")
			j, err := f.load()
			if err != nil {
				t.Fatal(err)
			}
			tc.record.Runtime = "compose"
			j.Records["old"] = tc.record
			if err := f.write(j); err != nil {
				t.Fatal(err)
			}
			out := f.out.(*bytes.Buffer)
			out.Reset()
			if err := f.status(t.Context(), false); (err != nil) != tc.failed {
				t.Errorf("status: %v, want a failure %t", err, tc.failed)
			}
			got := out.String()
			if !strings.Contains(got, "old   "+tc.want) || strings.Contains(got, "deploy old") || strings.Contains(got, "→ sudo herald down old\n") != tc.down {
				t.Errorf("want %q and down %t:\n%s", tc.want, tc.down, got)
			}
			out.Reset()
			f.run("down", "old")
			if got := out.String(); !strings.Contains(got, "stopped just now, no longer in the infrastructure\n") || strings.Contains(got, "deploy old") {
				t.Errorf("down:\n%s", got)
			}
			if err := f.status(t.Context(), false); err != nil {
				t.Errorf("after down: %v", err)
			}
		})
	}
}

func TestStatus_ClosedReleaseRequest(t *testing.T) {
	for _, reason := range []string{"manual", "expired"} {
		t.Run(reason, func(t *testing.T) {
			fakeDocker(t, "")
			f := newFixture(t)
			f.propose("web", protected)
			f.decide("approve")
			f.decide("approve")
			good := f.web().Version
			f.commit(f.app)
			f.event("main")
			f.run("drain", "")
			want := "an approved change waits"
			if reason == "manual" {
				f.propose("web", strings.Replace(protected, "release: approval", "release: manual", 1))
			} else {
				f.approveWeb()
				want = "expired"
			}
			j, err := f.load()
			if err != nil {
				t.Fatal(err)
			}
			if reason == "manual" {
				if err := f.reviews.Decide(j.Pending[""], "approve"); err != nil {
					t.Fatal(err)
				}
			} else {
				req := j.Pending["web"]
				req.Expires = time.Now().Add(-time.Minute)
				j.Pending["web"] = req
				if err := f.write(j); err != nil {
					t.Fatal(err)
				}
			}
			f.run("drain", "")
			out := f.out.(*bytes.Buffer)
			out.Reset()
			if err := f.status(t.Context(), false); err != nil || !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "sudo herald deploy web") || f.web().Version != good {
				t.Fatalf("status: %v\n%s", err, out)
			}
			f.run("sync", "")
			items, err := f.reviews.List()
			if err != nil || (len(items) == 1) != (reason == "expired") {
				t.Fatalf("after sync: %v, %v", items, err)
			}
		})
	}
}
