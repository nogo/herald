package deployer

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/git"
)

// Comparison is how a stack's entry compares with its record.
type Comparison string

const (
	New     Comparison = "new"     // no person has approved it on this server
	Changed Comparison = "changed" // it differs from the last version that worked
	Same    Comparison = "same"
)

// Compare compares a stack with its record. serverRepo is the server repo's
// clone, where a path stack's files come from.
//
// A deploy that failed counts as changed even when git shows no difference: the
// failed version replaced the one in the record, so reverting the commit has to
// deploy again, also when another version was blocked in between. An app push that failed does not count, because only a new app
// push may deploy a repo stack's code.
func Compare(ctx context.Context, serverRepo string, stack config.Stack, rec *Record) (Comparison, error) {
	switch {
	case rec.Approved.IsZero():
		return New, nil
	case rec.Deployed == nil, rec.Deployed.entryDiffers(stack):
		return Changed, nil
	case rec.Broken != "" && rec.Broken != TriggerAppPush:
		return Changed, nil
	case stack.Path == "":
		return Same, nil
	}
	from, ok := strings.CutPrefix(rec.Deployed.Version, "path@")
	if !ok || from == "" {
		return Changed, nil
	}
	changed, err := pathChanged(ctx, serverRepo, from, stack.Path)
	if err != nil || changed {
		return Changed, err
	}
	return Same, nil
}

// Pending reports whether the last attempt still needs somebody. compared is how
// the stack compares now: a version that was blocked and then reverted in the
// server repo is nobody's problem any more, because the app never left the old
// one. For an app repo's code only a deploy can tell.
func (r *Record) Pending(stack config.Stack, compared Comparison) bool {
	a := r.Attempt
	if a == nil || !a.Outcome.Bad() {
		return false
	}
	fromAppRepo := stack.Repo != "" && (a.Trigger == TriggerAppPush || a.Trigger == TriggerCommand)
	return r.Broken != "" || compared != Same || fromAppRepo
}

// pathChanged reports whether anything under subpath differs between a commit
// and HEAD.
func pathChanged(ctx context.Context, repoDir, from, subpath string) (bool, error) {
	err := git.CmdWithAuth(ctx, "", repoDir, "diff", "--quiet", from+"..HEAD", "--", subpath).Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return false, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return true, nil
	default: // the commit is gone, for example after a new clone
		return false, fmt.Errorf("comparing %s with %s: %w", subpath, from, err)
	}
}

// RunningStack returns the entry a stack runs with, for config.Running.
func RunningStack(servicesDir, name string) (config.Stack, bool) {
	rec, err := Instance{Dir: filepath.Join(servicesDir, name)}.Record()
	if err != nil || rec.Approved.IsZero() || rec.Deployed == nil || rec.Deployed.Entry == nil {
		return config.Stack{}, false
	}
	return *rec.Deployed.Entry, true
}

// versionRef returns the branch or tag of a version, without its commit.
func versionRef(version string) string {
	if i := strings.LastIndexByte(version, '@'); i >= 0 {
		return version[:i]
	}
	return version
}

// wantedRef is the branch or tag to deploy. A stack with a tag_pattern stays on
// the last tag it was asked to deploy: its entry names only a branch, and that
// branch is not what it releases.
func wantedRef(stack config.Stack, rec *Record, pushed string) string {
	if pushed != "" {
		return pushed
	}
	if stack.TagPattern == "" {
		return stack.Ref()
	}
	var last []string
	if rec.Attempt != nil && rec.Attempt.Outcome.Bad() {
		last = append(last, rec.Attempt.Version)
	}
	if rec.Deployed != nil {
		last = append(last, rec.Deployed.Version)
	}
	for _, version := range last {
		tag, isTag := strings.CutPrefix(versionRef(version), "refs/tags/")
		if ok, _ := path.Match(stack.TagPattern, tag); isTag && ok {
			return "refs/tags/" + tag
		}
	}
	return stack.Ref()
}
