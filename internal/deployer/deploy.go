package deployer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nogo/herald/internal/compose"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/git"
	"github.com/nogo/herald/internal/helper"
	"github.com/nogo/herald/internal/sockhttp"
	"github.com/nogo/herald/internal/ui"
)

// deployment is one running deploy of one stack.
type deployment struct {
	d     *Deployer
	cfg   *config.Config // the config it started with; a reload does not reach it
	name  string
	stack config.Stack
	inst  Instance
	rec   *Record
	ref   string // branch or tag of a repo stack
	ui    ui.UI
	// failedStep is the step whose error ended the deploy.
	failedStep string
}

// Deploy brings one stack to a version, in two phases. The check leaves the
// running app alone, and everything that can stop a deploy belongs in it. Only
// then does the deploy touch the app. Every trigger and every runtime takes this
// one way.
func (d *Deployer) Deploy(ctx context.Context, req Request) (res Result) {
	cfg := d.Config.Load()
	stack, known := cfg.Stacks[req.Stack]
	invalid := cfg.InvalidStacks[req.Stack]
	if !known && invalid == nil {
		return blocked(req.Stack, "", fmt.Errorf("stack %q not found in config", req.Stack))
	}
	if !config.ValidStackName(req.Stack) {
		return blocked(req.Stack, "", invalid) // the name is no safe directory
	}

	r := &deployment{d: d, cfg: cfg, name: req.Stack, stack: stack, inst: StackInstance(cfg, req.Stack), ui: d.ui()}
	started := time.Now()
	defer func() {
		r.ui.Done(req.Stack+" "+string(res.Outcome), !res.Outcome.Bad(), time.Since(started))
	}()

	if res, waits := r.waitsForPerson(ctx, req, invalid); waits {
		return res
	}
	if err := r.inst.createDir(); err != nil {
		return blocked(r.name, "", err)
	}
	unlock, err := r.inst.lock(ctx, func() {
		d.Logger.Warn("another deploy of this stack runs, waiting for it", "stack", r.name)
	})
	if err != nil {
		return blocked(r.name, "", err)
	}
	defer unlock()
	// `herald down` may have had the lock and taken the approval back.
	if res, waits := r.waitsForPerson(ctx, req, invalid); waits {
		return res
	}

	if req.Trigger == TriggerCommand && r.rec.Approved.IsZero() {
		r.rec.Approved = started.UTC()
	}
	r.ref = wantedRef(stack, r.rec, req.Ref)
	r.rec.Attempt = &Attempt{Trigger: req.Trigger, Version: r.plannedVersion(ctx), Commit: req.Commit, Started: started.UTC()}
	d.Logger.Info("deploy started", "stack", r.name, "trigger", req.Trigger, "version", r.rec.Attempt.Version)
	defer os.RemoveAll(r.inst.next().Dir) // holds secrets

	apply, err := r.check(ctx, invalid)
	if err != nil {
		return r.end(ctx, Blocked, err)
	}
	if err := apply(ctx); err != nil {
		return r.end(ctx, Failed, err)
	}
	if err := r.stillRunning(ctx); err != nil {
		return r.end(ctx, Failed, err)
	}
	return r.end(ctx, Deployed, nil)
}

// waitsForPerson reads the record and reports whether this trigger may not
// deploy the stack. Nothing is wrong then, so it is no failure; an entry that
// cannot be used is one, whoever has to deploy it.
func (r *deployment) waitsForPerson(ctx context.Context, req Request, invalid error) (Result, bool) {
	rec, err := r.inst.Record()
	if err != nil {
		return blocked(r.name, "", err), true
	}
	r.rec = rec
	if req.Trigger == TriggerCommand {
		return Result{}, false
	}
	var why string
	switch {
	case rec.Approved.IsZero() && invalid != nil:
		return blocked(r.name, "", invalid), true
	case rec.Stopped():
		why = "stopped with herald down"
	case rec.Approved.IsZero():
		why = "a first deploy is manual"
	case invalid != nil:
		return Result{}, false
	case req.Trigger != TriggerAppPush && !r.stack.AutoDeploy:
		why = "auto_deploy is off"
	default:
		return Result{}, false
	}
	command, errs := DeployCommand(r.name), []error{r.checkSecrets("")}
	if err := r.mayDeploy(ctx); errors.Is(err, sockhttp.ErrRefused) {
		command = "sudo herald deploy " + r.name // pinned
	} else {
		errs = append(errs, err)
	}
	message := why + "; on the server, " + command
	if err := errors.Join(append(errs, r.checkFiles()...)...); err != nil {
		message += "\nbefore that, fix: " + strings.ReplaceAll(err.Error(), "\n", "\nand: ")
	}
	return Result{Stack: r.name, Outcome: NeedsDeploy, Message: message}, true
}

// DeployCommand is the command that deploys a stack, ready to copy.
func DeployCommand(stack string) string { return "sudo -iu herald herald deploy " + stack }

// plannedVersion is the version before its source is here.
func (r *deployment) plannedVersion(ctx context.Context) string {
	switch {
	case r.stack.IsNative():
		return "native@" + r.stack.Native.SHA256
	case r.stack.Repo != "":
		return r.ref
	case r.stack.Path != "":
		commit, err := readDeployedCommit(ctx, r.serverRepo())
		if err != nil {
			return "path@"
		}
		return "path@" + commit
	}
	return ""
}

func (r *deployment) serverRepo() string { return config.DataDir(r.d.DataDir).Repo() }

// check runs every check and returns the function that deploys what it checked.
func (r *deployment) check(ctx context.Context, invalid error) (apply func(context.Context) error, err error) {
	if err := r.step("Check", func() error { return errors.Join(r.quickChecks(ctx, invalid)...) }); err != nil {
		return nil, err
	}
	if err := r.clearNext(); err != nil {
		return nil, err
	}
	switch {
	case r.stack.IsNative():
		return r.checkNative(ctx)
	case r.stack.IsQuadlet():
		return r.checkQuadlet(ctx)
	default:
		return r.checkCompose(ctx)
	}
}

// quickChecks needs no network, so it finds everything that is wrong at once:
// one push then shows every reason.
func (r *deployment) quickChecks(ctx context.Context, invalid error) []error {
	if invalid != nil {
		return []error{invalid} // there is no entry to check the rest of
	}
	return append([]error{
		r.checkSecrets(", then " + DeployCommand(r.name)),
		r.mayDeploy(ctx),
	}, r.checkFiles()...)
}

// checkSecrets reports the required secrets that are not set. then ends the
// advice.
func (r *deployment) checkSecrets(then string) error {
	missing, err := r.d.Secrets.MissingRequired(r.stack.Secrets)
	if err != nil {
		return fmt.Errorf("checking secrets: %w", err)
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("missing secrets: %s; on the server, sudo herald secret set <key> for each%s", strings.Join(missing, ", "), then)
}

// mayDeploy asks the helper whether it takes this stack from this user.
func (r *deployment) mayDeploy(ctx context.Context) error {
	switch {
	case r.stack.IsNative():
		rt, err := r.d.nativeRuntime()
		if err != nil {
			return err
		}
		return rt.MayDeploy(ctx, r.name)
	case r.stack.IsQuadlet():
		rt, err := r.d.quadletRuntime()
		if err != nil {
			return err
		}
		return rt.MayDeploy(ctx, r.name)
	}
	return nil // whoever runs compose stacks is in the docker group
}

// checkFiles checks the files of the server repo that the entry names.
func (r *deployment) checkFiles() []error {
	var errs []error
	exists := func(what, path string) {
		if _, err := os.Stat(path); err != nil {
			errs = append(errs, fmt.Errorf("%s not found", what))
		}
	}
	if r.stack.Path != "" {
		dir := filepath.Join(r.serverRepo(), r.stack.Path)
		if _, err := os.Stat(dir); err != nil {
			errs = append(errs, fmt.Errorf("path %q not found in the server repo", r.stack.Path))
		} else if r.stack.IsCompose() {
			errs = append(errs, checkPathRoute(r.stack, dir))
		}
	}
	if r.stack.EnvFile != "" {
		exists(fmt.Sprintf("env_file %q", r.stack.EnvFile), r.stack.EnvFile)
	}
	if r.stack.ConfigFile != "" {
		exists(fmt.Sprintf("config %q", r.stack.ConfigFile), filepath.Join(r.serverRepo(), r.stack.ConfigFile))
	}
	if r.stack.UpdateScript != "" {
		exists(fmt.Sprintf("update script %q", r.stack.UpdateScript), filepath.Join(r.serverRepo(), r.stack.UpdateScript))
	}
	return errs
}

func (r *deployment) clearNext() error {
	next := r.inst.next().Dir
	if err := os.RemoveAll(next); err != nil {
		return fmt.Errorf("clearing %s: %w", next, err)
	}
	if err := os.Mkdir(next, 0700); err != nil {
		return fmt.Errorf("creating %s: %w", next, err)
	}
	r.inst.giveToOwner(next)
	return nil
}

// stillRunning looks at the app once after the start. Only a real start shows a
// crash, a port in use or a broken migration.
func (r *deployment) stillRunning(ctx context.Context) error {
	if r.d.State == nil {
		return nil
	}
	return r.step("Still running", func() error {
		select {
		case <-time.After(r.d.Settle):
		case <-ctx.Done():
			return ctx.Err()
		}
		up, total, state, err := r.d.State(ctx, r.stack, r.inst, r.name)
		if err != nil {
			// Nobody knows then, which is no failure of the app.
			r.d.Logger.Warn("could not look at the app after its start", "stack", r.name, "error", err)
			return nil
		}
		if state != "running" {
			return fmt.Errorf("%d of %d running %s after the start; look at it on the server: %s",
				up, total, r.d.Settle.Round(time.Second), InspectCommand(r.stack, r.name))
		}
		return nil
	})
}

// InspectCommand shows a person what a stack's containers or services do.
func InspectCommand(stack config.Stack, name string) string {
	switch {
	case stack.IsNative():
		return "sudo journalctl -u " + helper.NativeService(name)
	case stack.IsQuadlet():
		services, _ := QuadletServices(name)
		if len(services) == 0 {
			services = []string{name + ".service"}
		}
		return "sudo journalctl -u " + strings.Join(services, " -u ")
	}
	return "docker compose -p " + projectPrefix + name + " logs --tail 50"
}

// end closes the attempt and turns it into the result.
func (r *deployment) end(ctx context.Context, outcome Outcome, err error) Result {
	a := r.rec.Attempt
	res := Result{Stack: r.name, Outcome: outcome, Version: a.Version, Err: err}
	if err != nil {
		res.Step, res.Message = r.failedStep, err.Error()
	}
	// Without the deploy's deadline, which may be what ended it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if outcome != Blocked && r.d.State != nil {
		_, _, res.State, _ = r.d.State(ctx, r.stack, r.inst, r.name)
	}
	r.rec.end(outcome, res.Message)
	if outcome == Deployed {
		stack := r.stack
		r.rec.Deployed = &DeployedRecord{Version: a.Version, Entry: &stack, At: a.Ended}
	}
	if saveErr := r.inst.save(r.rec); saveErr != nil {
		// The app is as the result says; only the memory of it is lost, and the
		// next sync deploys again.
		r.d.Logger.Error("deploy ended but its record was not written", "stack", r.name, "outcome", outcome, "error", saveErr)
	}
	duration := time.Since(a.Started).Round(time.Millisecond)
	if outcome == Deployed {
		r.d.Logger.Info("deploy ended", "stack", r.name, "outcome", outcome, "version", a.Version, "duration", duration)
	} else {
		r.d.Logger.Error("deploy ended", "stack", r.name, "outcome", outcome, "step", res.Step, "error", err, "duration", duration)
	}
	return res
}

// step records and reports fn as one named step. The record is written first: if
// the process dies in fn, it says where.
func (r *deployment) step(name string, fn func() error) error {
	return r.stepDetail(name, func() (string, error) { return "", fn() })
}

// stepDetail is step for one that has something to say on success.
func (r *deployment) stepDetail(name string, fn func() (string, error)) error {
	r.rec.Attempt.Step = name
	r.ui.Step(name)
	err := r.inst.save(r.rec)
	var detail string
	if err == nil {
		detail, err = fn()
	}
	if err != nil {
		r.ui.StepFail(err)
		r.failedStep = name
		return err
	}
	r.ui.StepDone(detail)
	return nil
}

// checkPathRoute resolves the route of a path stack against the compose file in
// dir, exactly as its deploy will.
func checkPathRoute(stack config.Stack, dir string) error {
	file, err := compose.FindComposeFile(dir)
	if err != nil {
		return err
	}
	_, _, err = selectStackRoute(filepath.Join(dir, file), stack.Service, stack.Port, stack.Upstream)
	return err
}

// readDeployedCommit returns the short HEAD commit hash of the given repo dir.
func readDeployedCommit(ctx context.Context, repoDir string) (string, error) {
	out, err := git.CmdWithAuth(ctx, "", repoDir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
