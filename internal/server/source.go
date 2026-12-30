package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func (spec stack) remote() string { return "git@github.com:" + spec.Repo + ".git" }
func (spec stack) ref() string {
	if spec.Release == "tagged" {
		return "refs/tags/*"
	}
	return spec.Branch
}

// commit asks GitHub which app commit the stack follows now. A delivery only
// wakes the worker, so an old notification cannot select an old commit.
func (spec stack) commit(ctx context.Context) (string, error) {
	if spec.Release == "tagged" {
		return spec.newestTag(ctx)
	}
	ref := "refs/heads/" + spec.Branch
	out, err := read(command(ctx, "git", "ls-remote", "--refs", "--exit-code", spec.remote(), ref), 1024)
	fields := strings.Fields(out)
	if err != nil || len(fields) != 2 || fields[1] != ref || !objectPattern.MatchString(fields[0]) {
		return "", fmt.Errorf("cannot find branch %s on GitHub, check the branch and SSH access, then retry", spec.Branch)
	}
	return fields[0], nil
}

var versionTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

func (spec stack) newestTag(ctx context.Context) (string, error) {
	out, err := read(command(ctx, "git", "ls-remote", "--tags", "--sort=version:refname", spec.remote(), "v*"), 1<<20)
	if err != nil {
		return "", errors.New("cannot list version tags on GitHub, check SSH access, then retry")
	}
	var newest, commit string
	for line := range strings.Lines(out) {
		hash, tag, _ := strings.Cut(strings.TrimSpace(line), "\trefs/tags/")
		// An annotated tag has two lines. The one with ^{} names the commit.
		tag, peeled := strings.CutSuffix(tag, "^{}")
		if versionTag.MatchString(tag) && (tag != newest || peeled) {
			newest, commit = tag, hash
		}
	}
	if !objectPattern.MatchString(commit) {
		return "", errors.New("no vMAJOR.MINOR.PATCH tag found")
	}
	return commit, nil
}

// fetch puts the files of one exact commit into the empty directory src. It
// names no branch or tag, so a push in the meantime cannot change the result.
func (spec stack) fetch(ctx context.Context, commit, src string) error {
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"fetch", "--quiet", "--depth=1", "--no-tags", spec.remote(), commit},
		{"checkout", "--quiet", "--detach", commit},
	} {
		if err := command(ctx, "git", append([]string{"-C", src}, args...)...).Run(); err != nil {
			return fmt.Errorf("git %s failed for app commit %s, check GitHub SSH access", args[0], commit)
		}
	}
	return os.RemoveAll(filepath.Join(src, ".git"))
}
