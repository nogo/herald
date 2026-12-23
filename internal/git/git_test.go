package git

import (
	"os"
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
