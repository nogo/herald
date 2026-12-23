// Package git provides authenticated git operations for herald.
package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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

// Update gives the clone at live the commit and the .git of the clone at fresh,
// and leaves fresh without its .git. It changes live in place and keeps the files
// that git does not track.
//
// A container may have written to live. So git runs with fresh's configuration and
// takes from live's .git only the index, the list of files the old commit had: a
// .git/config can name programs that git starts.
func Update(ctx context.Context, live, fresh string) error {
	gitDir := filepath.Join(fresh, ".git")
	if err := copyIndex(live, gitDir); err != nil {
		return err
	}
	if err := run(CmdWithAuth(ctx, "", fresh, "--git-dir="+gitDir, "--work-tree="+live, "reset", "--hard", "HEAD"), "git reset"); err != nil {
		return err
	}
	// Two renames, so that live is without a .git for as short as possible.
	if err := os.Rename(filepath.Join(live, ".git"), filepath.Join(fresh, ".git.old")); err != nil {
		return fmt.Errorf("replacing the clone's .git: %w", err)
	}
	if err := os.Rename(gitDir, filepath.Join(live, ".git")); err != nil {
		return fmt.Errorf("replacing the clone's .git: %w", err)
	}
	return nil
}

// copyIndex replaces the index in gitDir with live's. Without one, git would leave
// files behind that the new commit deleted.
func copyIndex(live, gitDir string) error {
	root, err := os.OpenRoot(live) // a link out of live is an error
	if err != nil {
		return fmt.Errorf("opening the clone: %w", err)
	}
	defer root.Close()
	in, err := root.Open(filepath.Join(".git", "index"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the clone's index: %w", err)
	}
	defer in.Close()
	out, err := os.Create(filepath.Join(gitDir, "index"))
	if err != nil {
		return fmt.Errorf("writing the index: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return fmt.Errorf("copying the index: %w", err)
	}
	return out.Close()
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
