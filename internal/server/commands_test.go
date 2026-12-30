package server

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// lock holds the journal lock, as a worker does.
func lock(t *testing.T, s server) (unlock func()) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return func() { f.Close() }
}

// A wrong call gets its answer without an installed server.
func TestRun_WrongCallSaysWhatIsRight(t *testing.T) {
	for want, args := range map[string][]string{
		`unknown command "statsu", herald help`: {"statsu"},
		"usage: sudo herald deploy STACK":       {"deploy"},
		"usage: sudo herald status":             {"status", "web"},
		"usage: sudo herald review [ID]":        {"review", "a", "b"},
		"usage: sudo herald approve SHA":        {"approve"},
	} {
		if err := Run(t.Context(), args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("herald %v: %v, want %q", args, err, want)
		}
	}
}

func TestHelp_ListsOnlyCommandsForPeople(t *testing.T) {
	var out bytes.Buffer
	s := server{out: &out}
	s.help()
	for _, group := range verbs {
		for _, v := range group {
			if !strings.Contains(out.String(), "\n  "+v.name) {
				t.Errorf("help lacks %s", v.name)
			}
		}
	}
	for _, v := range internal {
		if strings.Contains(out.String(), "\n  "+v.name) {
			t.Errorf("help shows the internal command %s", v.name)
		}
	}
}

// A compromised worker shares the account of the process that root starts. That
// process must not hold root's terminal, session or environment.
func TestHandOver_KeepsRootsTerminalAndEnvironment(t *testing.T) {
	bin := t.TempDir()
	put(t, filepath.Join(bin, "runuser"), `#!/bin/sh
read -r stat </proc/$$/stat
set -- "$*" $stat
[ "$7" = "$$" ] && echo own session
[ -p /proc/$$/fd/1 ] && echo stdout is a pipe
[ "$(readlink /proc/$$/fd/0)" = /dev/null ] && echo no input
echo "call $1"
env
exit 1
`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("ROOT_TOKEN", "hidden")
	// A real file stands in for the terminal. A child would inherit it as is.
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	err = server{out: out, terminal: true}.handOver(t.Context(), worker, "deploy", "web")
	if shown := new(Shown); !errors.As(err, shown) {
		t.Errorf("err = %v, want one that the child explained", err)
	}
	got := contents(t, out.Name())
	for _, want := range []string{"own session", "stdout is a pipe", "no input", "call -u herald -- /usr/local/bin/herald deploy web", "HOME=/home/herald", "CLICOLOR_FORCE=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "ROOT_TOKEN") {
		t.Errorf("root's environment leaked:\n%s", got)
	}
}

func TestFollow_WaitsForTheWorkerAndShowsTheResult(t *testing.T) {
	fakeDocker(t, " *' up '*) sleep 0.5;;")
	f := newFixture(t)
	f.propose(`{"server":"test","stacks":{"web":{"runtime":"compose","repo":"demo/app","branch":"main"}}}`)
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %v %+v", err, items)
	}
	if err := f.reviews.Decide(items[0], "approve"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	watcher := f.server
	watcher.out, watcher.patience = &out, time.Minute
	done := make(chan error)
	go func() { done <- watcher.follow(t.Context()) }()
	f.run("drain", "")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"  web   deploying\n", "test · all quiet\n", "deployed " + short(f.web().Version) + " just now"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, &out)
		}
	}
}

func TestFollow_GivesUpOnAWorkerThatNeverComes(t *testing.T) {
	f := newFixture(t)
	f.propose(protected)
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %v %+v", err, items)
	}
	if err := f.reviews.Decide(items[0], "approve"); err != nil {
		t.Fatal(err)
	}
	if err := f.follow(t.Context()); err == nil || !strings.Contains(err.Error(), "herald.drain.path") {
		t.Fatalf("err = %v, want a hint at the worker's unit", err)
	}
}
