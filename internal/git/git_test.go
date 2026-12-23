package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateRef(t *testing.T) {
	valid := []string{"main", "feature/foo-bar", "refs/tags/v1.2.3", "v1.2.3-rc.1+build", "release_2024"}
	for _, ref := range valid {
		if err := ValidateRef(ref); err != nil {
			t.Errorf("ValidateRef(%q) = %v, want nil", ref, err)
		}
	}

	invalid := []string{
		"",                      // empty
		"--upload-pack=/bin/sh", // option injection
		"-x",                    // leading dash
		"feature foo",           // space
		"foo;rm -rf",            // shell metachar
		"foo$bar",               // expansion char
	}
	for _, ref := range invalid {
		if err := ValidateRef(ref); err == nil {
			t.Errorf("ValidateRef(%q) = nil, want error", ref)
		}
	}
}

func TestRepoURL(t *testing.T) {
	tests := []struct {
		repo, want string
	}{
		{"owner/repo", "https://github.com/owner/repo.git"},
		{"nogo/budget-app", "https://github.com/nogo/budget-app.git"},
	}
	for _, tc := range tests {
		got := RepoURL(tc.repo)
		if got != tc.want {
			t.Errorf("RepoURL(%q) = %q, want %q", tc.repo, got, tc.want)
		}
	}
}

func TestCmdWithAuth(t *testing.T) {
	ctx := t.Context()

	// Without token: no credential helper env vars
	cmd := CmdWithAuth(ctx, "", "/tmp", "status")
	hasCredHelper := false
	for _, e := range cmd.Env {
		if e == "GIT_CONFIG_COUNT=1" {
			hasCredHelper = true
		}
	}
	if hasCredHelper {
		t.Error("expected no credential helper without token")
	}

	// With token: credential helper set
	cmd = CmdWithAuth(ctx, "ghp_test", "/tmp", "clone", "url")
	hasCredHelper = false
	for _, e := range cmd.Env {
		if e == "GIT_CONFIG_COUNT=1" {
			hasCredHelper = true
		}
	}
	if !hasCredHelper {
		t.Error("expected credential helper with token")
	}

	// git passes the helper's text to sh as an argument, which ps shows.
	if text := strings.Join(cmd.Env, "\n"); strings.Count(text, "ghp_test") != 1 || !strings.Contains(text, "HERALD_GIT_TOKEN=ghp_test") {
		t.Errorf("the token is not only in its own variable:\n%s", text)
	}

	// Verify hooks are disabled
	if cmd.Args[1] != "-c" || cmd.Args[2] != "core.hooksPath=/dev/null" {
		t.Errorf("expected hooks disabled, got args: %v", cmd.Args[:4])
	}
}

// git itself has to get the token out of the variable.
func TestCmdWithAuth_GitGetsTheToken(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	cmd := CmdWithAuth(t.Context(), "ghp_test", t.TempDir(), "credential", "fill")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "username=x-access-token\npassword=ghp_test\n") {
		t.Errorf("git credential fill: %v\n%s", err, out)
	}
}

func TestUpdate(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	dir := t.TempDir()
	origin, live, fresh := filepath.Join(dir, "origin"), filepath.Join(dir, "live"), filepath.Join(dir, "fresh")
	git := func(in string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", in, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	put := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(origin, "conf/a"), "1")
	put(filepath.Join(origin, "conf/old"), "1")
	git(origin, "init", "-q", "-b", "main")
	git(origin, "add", "-A")
	git(origin, "commit", "-qm", "1")
	if err := Clone(t.Context(), "", live, "file://"+origin, "main"); err != nil {
		t.Fatal(err)
	}
	put(filepath.Join(origin, "conf/a"), "2")
	put(filepath.Join(origin, "conf/new"), "2")
	git(origin, "rm", "-q", "conf/old")
	git(origin, "add", "-A")
	git(origin, "commit", "-qm", "2")
	if err := Clone(t.Context(), "", fresh, "file://"+origin, "main"); err != nil {
		t.Fatal(err)
	}

	// What a container that had the clone mounted can leave behind.
	ran := filepath.Join(dir, "ran")
	put(filepath.Join(dir, "evil"), "#!/bin/sh\ntouch "+ran+"\n")
	git(live, "config", "core.fsmonitor", filepath.Join(dir, "evil"))
	put(filepath.Join(live, "data/db"), "the app's own")

	if err := Update(t.Context(), live, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("git ran the program that the clone's .git/config names")
	}
	for path, want := range map[string]string{"conf/a": "2", "conf/new": "2", "data/db": "the app's own"} {
		if got, _ := os.ReadFile(filepath.Join(live, path)); string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(live, "conf/old")); err == nil {
		t.Error("a file that the new commit deleted is still there")
	}
	want, _ := Head(t.Context(), origin)
	if got, err := Head(t.Context(), live); err != nil || got != want {
		t.Errorf("HEAD = %s, %v; want %s", got, err, want)
	}
}
