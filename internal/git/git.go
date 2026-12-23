// Package git provides authenticated git operations for herald.
package git

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// CmdWithAuth creates a git command with token-based credential helper.
// Keeps tokens out of URLs, process args, and .git/config.
// Disables git hooks for security.
func CmdWithAuth(ctx context.Context, token, dir string, args ...string) *exec.Cmd {
	gitArgs := append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "safe.directory=*",
	}, args...)
	cmd := exec.CommandContext(ctx, "git", gitArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if token != "" {
		// git runs the helper as an argument of sh, which every user sees in ps. So
		// the text names the variable, and the token stays in the environment.
		const helper = `!f() { echo username=x-access-token; echo "password=$HERALD_GIT_TOKEN"; }; f`
		cmd.Env = append(cmd.Env,
			"HERALD_GIT_TOKEN="+token,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=credential.helper",
			"GIT_CONFIG_VALUE_0="+helper,
		)
	}
	return cmd
}

// PullFFOnly runs git pull --ff-only in a directory with auth.
func PullFFOnly(ctx context.Context, token, dir string) (string, error) {
	cmd := CmdWithAuth(ctx, token, dir, "pull", "--ff-only")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// RepoURL returns the HTTPS clone URL for a GitHub repo.
func RepoURL(repo string) string {
	return fmt.Sprintf("https://github.com/%s.git", repo)
}

// ValidateRef rejects git refs that could be misinterpreted as command-line
// options (argument injection, e.g. "--upload-pack=...") or that contain unsafe
// characters. It allows branch names, tag names, and full refspecs such as
// "refs/tags/v1.2.3". Refs reaching git from webhooks are partly
// attacker-influenced, so they are validated before use.
func ValidateRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("empty git ref")
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("invalid git ref %q: must not begin with '-'", ref)
	}
	for _, r := range ref {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == '-' || r == '/' || r == '+':
		default:
			return fmt.Errorf("invalid git ref %q: contains unsupported character %q", ref, string(r))
		}
	}
	return nil
}

// Clone clones the head of ref into dir, which must not exist. ref may be a branch
// ("main") or a full tag ref ("refs/tags/v1.2.3").
func Clone(ctx context.Context, token, dir, url, ref string) error {
	if err := ValidateRef(ref); err != nil {
		return err
	}
	// git clone --branch takes branch and tag names, not full refs.
	return run(CmdWithAuth(ctx, token, "", "clone",
		"--branch", strings.TrimPrefix(ref, "refs/tags/"), "--single-branch", "--depth", "1", url, dir), "git clone")
}

// Fetch brings the head of ref from url into the clone at dir as FETCH_HEAD. It
// changes no file of the working tree. git's cleanup, when it is due, ends before
// Fetch does, so the caller can copy the repository.
func Fetch(ctx context.Context, token, dir, url, ref string) error {
	if err := ValidateRef(ref); err != nil {
		return err
	}
	return run(CmdWithAuth(ctx, token, dir, "-c", "gc.autoDetach=false", "-c", "maintenance.autoDetach=false",
		"fetch", url, ref), "git fetch")
}

// ResetHard makes the working tree at dir the tree of commit.
func ResetHard(ctx context.Context, dir, commit string) error {
	return run(CmdWithAuth(ctx, "", dir, "reset", "--hard", commit), "git reset")
}

// Head returns the full hash of HEAD in dir.
func Head(ctx context.Context, dir string) (string, error) {
	out, err := CmdWithAuth(ctx, "", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("reading HEAD of %s: %w", dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// RemoteHead returns the commit a remote branch or tag points to, or "" when it
// does not exist.
func RemoteHead(ctx context.Context, token, url, ref string) (string, error) {
	if err := ValidateRef(ref); err != nil {
		return "", err
	}
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + ref
	}
	out, err := CmdWithAuth(ctx, token, "", "ls-remote", url, ref).Output()
	if err != nil {
		return "", fmt.Errorf("git ls-remote: %w", err)
	}
	hash, _, _ := strings.Cut(string(out), "\t")
	return strings.TrimSpace(hash), nil
}

func run(cmd *exec.Cmd, what string) error {
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", what, err, strings.TrimSpace(string(out)))
	}
	return nil
}
