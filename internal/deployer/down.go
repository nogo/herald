package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nogo/herald/internal/caddy"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
	"github.com/nogo/herald/internal/runner"
	"github.com/nogo/herald/internal/ui"
)

// Orphan is a stack that is on this server and has no entry any more.
type Orphan struct {
	Name    string `json:"name"`
	Runtime string `json:"runtime"`
}

// Where the helper installs the units of Quadlet and native stacks. Tests
// replace them.
var (
	quadletDir    = helper.DefaultQuadletDir
	nativeUnitDir = "/etc/systemd/system"
)

// Orphans lists the stacks of every runtime that have no entry in cfg. An entry
// with a mistake is still an entry. Nothing removes an orphan but `herald down`.
func Orphans(ctx context.Context, cfg *config.Config) []Orphan {
	var out []Orphan
	add := func(name, runtime string) {
		_, configured := cfg.Stacks[name]
		if _, invalid := cfg.InvalidStacks[name]; !configured && !invalid {
			out = append(out, Orphan{Name: name, Runtime: runtime})
		}
	}
	for _, project := range composeProjects(ctx) {
		if name, ok := StackNameOf(project); ok && project != caddy.ProjectName {
			add(name, config.RuntimeCompose)
		}
	}
	// The helper keeps one directory of units per Quadlet stack. The ones that
	// start with a dot or end in .old are its own, from a swap in progress.
	dirs, _ := os.ReadDir(quadletDir)
	for _, e := range dirs {
		if e.IsDir() && config.ValidStackName(e.Name()) {
			add(e.Name(), config.RuntimeQuadlet)
		}
	}
	units, _ := filepath.Glob(filepath.Join(nativeUnitDir, helper.NativeService("*")))
	for _, unit := range units {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(unit), projectPrefix), ".service")
		if helper.IsNativeUnit(unit, name) {
			add(name, config.RuntimeNative)
		}
	}
	return out
}

// composeProjects lists every compose project of the server. Best-effort: a
// server without Docker has none.
func composeProjects(ctx context.Context) []string {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil
	}
	out, err := exec.CommandContext(ctx, "docker", "compose", "ls", "--format", "json", "--all").Output()
	if err != nil {
		return nil
	}
	var projects []struct{ Name string }
	if json.Unmarshal(out, &projects) != nil {
		return nil
	}
	names := make([]string, len(projects))
	for i, p := range projects {
		names[i] = p.Name
	}
	return names
}

// Down stops a stack and takes its approval back, so no push starts it again. It
// also works for an orphan. removeVolumes removes a compose stack's named
// volumes too.
func (d *Deployer) Down(ctx context.Context, name string, removeVolumes bool) (err error) {
	u := d.ui()
	start := time.Now()
	defer func() {
		summary := name + " stopped"
		if err != nil {
			summary = name + " not stopped"
		}
		u.Done(summary, err == nil, time.Since(start))
	}()

	cfg := d.Config.Load()
	if !config.ValidStackName(name) {
		return fmt.Errorf("%q is not a stack name", name)
	}
	inst := StackInstance(cfg, name)
	rec, err := inst.Record()
	if err != nil {
		return err
	}
	stack, err := d.stackToStop(ctx, cfg, name, rec)
	if err != nil {
		return err
	}

	stop, err := d.stopper(ctx, u, inst, name, stack, removeVolumes)
	if err != nil {
		return err
	}

	if _, statErr := os.Stat(inst.Dir); statErr == nil {
		unlock, err := inst.lock(ctx, func() { d.Logger.Warn("a deploy of this stack runs, waiting for it", "stack", name) })
		if err != nil {
			return err
		}
		defer unlock()
		if rec, err = inst.Record(); err != nil {
			return err
		}
		// First, so that a stop which fails halfway is not undone by a push.
		if !rec.Approved.IsZero() {
			rec.Approved = time.Time{}
			if err := inst.save(rec); err != nil {
				return err
			}
		}
	}
	return stop()
}

// stopper returns what stops the stack, or an error if it cannot be asked for.
func (d *Deployer) stopper(ctx context.Context, u ui.UI, inst Instance, name string, stack config.Stack, removeVolumes bool) (func() error, error) {
	switch {
	case stack.IsQuadlet():
		if removeVolumes {
			return nil, errors.New("herald does not remove Quadlet volumes; remove them with: sudo podman volume rm systemd-<name> (the .volume file's name without its extension)")
		}
		rt, err := d.quadletRuntime()
		if err != nil {
			return nil, err
		}
		return func() error { return uiStep(u, "Stop units", func() error { return rt.DownQuadlet(ctx, name) }) }, nil
	case stack.IsNative():
		if removeVolumes {
			return nil, errors.New("a native stack has no volumes; its state stays in /var/lib/private/herald-" + name)
		}
		rt, err := d.nativeRuntime()
		if err != nil {
			return nil, err
		}
		return func() error { return uiStep(u, "Stop service", func() error { return rt.DownNative(ctx, name) }) }, nil
	}
	return func() error {
		return uiStep(u, "Compose down", func() error { return d.composeDown(ctx, u, inst, stack, removeVolumes) })
	}, nil
}

// stackToStop returns the entry the stack runs with, which its record knows best:
// config.yml may already describe the next runtime, or nothing at all.
func (d *Deployer) stackToStop(ctx context.Context, cfg *config.Config, name string, rec *Record) (config.Stack, error) {
	if rec.Deployed != nil && rec.Deployed.Entry != nil {
		return *rec.Deployed.Entry, nil
	}
	if stack, ok := cfg.Stacks[name]; ok {
		return stack, nil
	}
	for _, o := range Orphans(ctx, &config.Config{}) {
		if o.Name == name {
			return config.Stack{Runtime: o.Runtime}, nil
		}
	}
	return config.Stack{}, fmt.Errorf("stack %q not found: it is not in config, and nothing on this server belongs to it", name)
}

func (d *Deployer) composeDown(ctx context.Context, u ui.UI, inst Instance, stack config.Stack, removeVolumes bool) error {
	// Compose finds the containers by their project name alone, so the files are
	// only used while they are there. An orphan's may be gone.
	args, dir := []string{"compose", "--project-name", inst.Project}, ""
	if stack.Repo != "" || stack.Path != "" {
		if file, err := inst.ComposeFile(stack); err == nil {
			if _, err := os.Stat(file); err == nil {
				cctx := inst.composeContext(file)
				args, dir = cctx.BaseArgs(), cctx.WorkDir
			}
		}
	}
	args = append(args, "--progress", "plain", "down", "--remove-orphans")
	if removeVolumes {
		args = append(args, "--volumes")
	}
	d.Logger.Info("compose down", "project", inst.Project, "remove_volumes", removeVolumes)
	sw := u.StreamWriter()
	defer ui.FlushStreamWriter(u)
	return runner.RunCmdStream(ctx, d.Logger, dir, sw, sw, "docker", args...)
}

// uiStep reports fn to u as one named step.
func uiStep(u ui.UI, name string, fn func() error) error {
	u.Step(name)
	if err := fn(); err != nil {
		u.StepFail(err)
		return err
	}
	u.StepDone("")
	return nil
}
