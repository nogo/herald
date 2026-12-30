package server

import (
	"context"
	"errors"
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

func (spec stack) head(ctx context.Context) (string, error) {
	ref := "refs/heads/" + spec.Branch
	out, err := read(command(ctx, "git", "ls-remote", "--refs", "--exit-code", spec.remote(), ref), 1024)
	fields := strings.Fields(out)
	if err != nil || len(fields) != 2 || fields[1] != ref || !objectPattern.MatchString(fields[0]) {
		return "", errors.New("cannot resolve configured branch")
	}
	return fields[0], nil
}

var versionTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// A delivery only wakes the worker. Select the newest stable version from
// the approved remote, even if an old notification was delivered again.
func (spec stack) sourceRef(ctx context.Context) (string, error) {
	if spec.Release != "tagged" {
		return spec.Branch, nil
	}
	out, err := read(command(ctx, "git", "ls-remote", "--refs", "--tags", "--sort=version:refname", spec.remote(), "v*"), 1<<20)
	if err != nil {
		return "", errors.New("listing version tags failed")
	}
	var latest string
	for line := range strings.SplitSeq(out, "\n") {
		_, tag, ok := strings.Cut(line, "\trefs/tags/")
		if ok && versionTag.MatchString(tag) {
			latest = tag
		}
	}
	if latest == "" {
		return "", errors.New("no vMAJOR.MINOR.PATCH tag found")
	}
	return latest, nil
}

// fetch clones the release into src and returns its commit. A branch and a tag
// may share a name, so it checks which of them Git picked.
func (spec stack) fetch(ctx context.Context, src string) (string, error) {
	ref, err := spec.sourceRef(ctx)
	if err != nil {
		return "", err
	}
	if err := command(ctx, "git", "clone", "--depth=1", "--single-branch", "--no-tags", "--branch", ref, "--", spec.remote(), src).Run(); err != nil {
		return "", errors.New("fetching approved branch failed, check GitHub SSH access")
	}
	if spec.Release == "tagged" {
		if command(ctx, "git", "-C", src, "symbolic-ref", "-q", "HEAD").Run() == nil {
			return "", errors.New("ambiguous tag and branch")
		}
	} else {
		head, err := read(command(ctx, "git", "-C", src, "symbolic-ref", "HEAD"), 256)
		if err != nil || strings.TrimSpace(head) != "refs/heads/"+spec.Branch {
			return "", errors.New("source must be a branch")
		}
	}
	hash, err := read(command(ctx, "git", "-C", src, "rev-parse", "HEAD"), 64)
	version := strings.TrimSpace(hash)
	if err != nil || !objectPattern.MatchString(version) {
		return "", errors.New("reading app commit failed")
	}
	return version, nil
}
