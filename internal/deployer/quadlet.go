package deployer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/systemd"
	"github.com/nogo/herald/internal/ui"
)

// A Quadlet stack runs as rootless Podman containers in the herald user's own
// systemd manager. Herald copies the stack's Quadlet files into QuadletRoot,
// stores its secrets as Podman secrets, and restarts the generated services.
// Herald runs Podman only through `systemd-run --user`: herald.service's
// sandbox (RestrictNamespaces, read-only /run/user) makes a direct podman call
// fail, while the user manager runs it outside that sandbox.

// quadletGenerators are the places distributions install the Quadlet
// generator, tried in order. The dry-run check uses the first that exists.
var quadletGenerators = []string{
	"/usr/lib/systemd/user-generators/podman-user-generator",
	"/usr/libexec/podman/quadlet",
	"/usr/lib/podman/quadlet",
}

// quadletUnit is one Quadlet file of a stack.
type quadletUnit struct {
	file string // base name, e.g. "mail-web.container"
	name string // file without extension
	ext  string // ".container", ".pod", ...
}

// serviceSuffix maps each Quadlet file type to the suffix of the systemd
// service Quadlet generates for it.
var serviceSuffix = map[string]string{
	".container": ".service",
	".kube":      ".service",
	".pod":       "-pod.service",
	".build":     "-build.service",
	".image":     "-image.service",
	".network":   "-network.service",
	".volume":    "-volume.service",
}

func (u quadletUnit) service() string { return u.name + serviceSuffix[u.ext] }

// main reports whether the unit is something herald starts and stops: a
// container, pod or kube. Networks and volumes are pulled in as dependencies.
func (u quadletUnit) main() bool {
	return u.ext == ".container" || u.ext == ".pod" || u.ext == ".kube"
}

// rebuild reports whether restarting the unit builds or pulls an image, which
// must happen before the containers using it restart.
func (u quadletUnit) rebuild() bool { return u.ext == ".build" || u.ext == ".image" }

// QuadletRoot is the directory herald installs stack units into, one
// subdirectory per stack: ~/.config/containers/systemd/herald.
func QuadletRoot() (string, error) {
	dir, err := systemd.QuadletDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "herald"), nil
}

// QuadletServices lists the systemd services herald starts for an installed
// Quadlet stack (from .container, .pod and .kube files), sorted. It returns
// nil and no error when the stack has no installed units.
func QuadletServices(stackName string) ([]string, error) {
	root, err := QuadletRoot()
	if err != nil {
		return nil, err
	}
	units, err := listQuadletUnits(filepath.Join(root, stackName))
	if err != nil {
		return nil, err
	}
	return mainServices(units), nil
}

// listQuadletUnits returns the Quadlet files at the top level of dir, sorted.
// A missing dir yields no units.
func listQuadletUnits(dir string) ([]quadletUnit, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	var units []quadletUnit
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if e.IsDir() || serviceSuffix[ext] == "" {
			continue
		}
		units = append(units, quadletUnit{file: e.Name(), name: strings.TrimSuffix(e.Name(), ext), ext: ext})
	}
	return units, nil
}

func mainServices(units []quadletUnit) []string {
	var out []string
	for _, u := range units {
		if u.main() {
			out = append(out, u.service())
		}
	}
	slices.Sort(out)
	return out
}

// checkQuadletFiles validates a stack's Quadlet files before anything is
// installed. Names must carry the stack name so two stacks, or a stack and a
// host unit, never generate the same service.
func checkQuadletFiles(dir, stackName string) ([]quadletUnit, error) {
	units, err := listQuadletUnits(dir)
	if err != nil {
		return nil, err
	}
	if len(units) == 0 {
		return nil, fmt.Errorf("no Quadlet files (.container, .pod, .network, .volume, .build, .image, .kube) in %s", dir)
	}
	services := map[string]string{}
	for _, u := range units {
		if u.name != stackName && !strings.HasPrefix(u.name, stackName+"-") {
			return nil, fmt.Errorf("%s: name it %s%s or %s-<name>%s, so its service cannot collide with another stack's", u.file, stackName, u.ext, stackName, u.ext)
		}
		if prev, dup := services[u.service()]; dup {
			return nil, fmt.Errorf("%s and %s both generate %s", prev, u.file, u.service())
		}
		services[u.service()] = u.file
		if !u.main() {
			continue
		}
		hasInstall, hasServiceName, err := scanQuadletFile(filepath.Join(dir, u.file))
		if err != nil {
			return nil, err
		}
		if hasServiceName {
			return nil, fmt.Errorf("%s: ServiceName= is not supported; herald derives the service from the file name", u.file)
		}
		if !hasInstall {
			return nil, fmt.Errorf("%s: add [Install] WantedBy=default.target so it starts at boot", u.file)
		}
	}
	return units, nil
}

func scanQuadletFile(path string) (hasInstall, hasServiceName bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return false, false, fmt.Errorf("reading %s: %w", filepath.Base(path), err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "[Install]":
			hasInstall = true
		case strings.HasPrefix(line, "ServiceName="):
			hasServiceName = true
		}
	}
	if err := sc.Err(); err != nil {
		return false, false, fmt.Errorf("reading %s: %w", filepath.Base(path), err)
	}
	return hasInstall, hasServiceName, nil
}

// copyUnits copies the named unit files from src into dst, which must exist.
func copyUnits(src, dst string, units []quadletUnit) error {
	for _, u := range units {
		data, err := os.ReadFile(filepath.Join(src, u.file))
		if err != nil {
			return fmt.Errorf("reading %s: %w", u.file, err)
		}
		if err := os.WriteFile(filepath.Join(dst, u.file), data, 0644); err != nil {
			return fmt.Errorf("writing %s: %w", u.file, err)
		}
	}
	return nil
}

// stageQuadlet copies the units into the instance's stage dir and runs the
// Quadlet generator over the stage alone. A rejected file fails here, before
// the installed units change.
func stageQuadlet(ctx context.Context, logger *slog.Logger, inst Instance, units []quadletUnit) error {
	stage := inst.QuadletStageDir()
	if err := os.RemoveAll(stage); err != nil {
		return fmt.Errorf("clearing stage: %w", err)
	}
	if err := os.MkdirAll(stage, 0755); err != nil {
		return fmt.Errorf("creating stage: %w", err)
	}
	if err := copyUnits(inst.RepoDir(), stage, units); err != nil {
		return err
	}

	gen := ""
	for _, p := range quadletGenerators {
		if _, err := os.Stat(p); err == nil {
			gen = p
			break
		}
	}
	if gen == "" {
		// Best-effort: without the generator the LoadState check after
		// daemon-reload still catches a unit Quadlet refused.
		logger.Warn("quadlet generator not found; skipping dry-run", "tried", quadletGenerators)
		return nil
	}
	cmd := exec.CommandContext(ctx, gen, "-user", "-dryrun")
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+stage)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("quadlet rejected the units: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// deliverQuadletSecrets stores each secret as the Podman secret
// <stack>.<target>. Stack names cannot contain '.', so names never collide
// between stacks. The value travels on stdin, never on a command line.
func (d *Deployer) deliverQuadletSecrets(ctx context.Context, stackName string, refs []config.SecretRef) (int, error) {
	// Resolve sorts values by type; routing every ref to the docker-secret map
	// gives one map keyed by target, which is all Podman needs.
	typed := make([]config.SecretRef, len(refs))
	for i, r := range refs {
		r.Type = "docker-secret"
		typed[i] = r
	}
	_, values, err := d.Secrets.Resolve(typed)
	if err != nil {
		return 0, fmt.Errorf("resolving secrets: %w", err)
	}
	for _, target := range slices.Sorted(maps.Keys(values)) {
		name := stackName + "." + target
		cmd := systemd.UserCommand(ctx, "systemd-run", "--user", "--wait", "--pipe", "--quiet",
			"podman", "secret", "create", "--replace", name, "-")
		cmd.Stdin = strings.NewReader(values[target])
		if out, err := cmd.CombinedOutput(); err != nil {
			return 0, fmt.Errorf("storing podman secret %s: %w: %s", name, err, strings.TrimSpace(string(out)))
		}
	}
	if len(values) > 0 {
		d.Logger.Info("podman secrets stored", "stack", stackName, "targets", slices.Sorted(maps.Keys(values)))
	}
	return len(values), nil
}

// installQuadlet replaces the stack's installed units with the staged ones.
// Services that the new units no longer define are stopped first; after the
// swap they would keep running with no unit file behind them.
func installQuadlet(ctx context.Context, inst Instance, stackName string, units []quadletUnit) error {
	root, err := QuadletRoot()
	if err != nil {
		return err
	}
	target := filepath.Join(root, stackName)
	old, err := listQuadletUnits(target)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, s := range mainServices(units) {
		keep[s] = true
	}
	var gone []string
	for _, s := range mainServices(old) {
		if !keep[s] {
			gone = append(gone, s)
		}
	}
	if len(gone) > 0 {
		if err := systemctlUser(ctx, append([]string{"stop"}, gone...)...); err != nil {
			return err
		}
	}

	// Build the new dir outside Quadlet's scan, so a half-written copy is
	// never seen, then swap it in.
	tmp := filepath.Join(filepath.Dir(filepath.Dir(root)), ".herald-"+stackName+".new")
	if err := os.RemoveAll(tmp); err != nil {
		return fmt.Errorf("clearing %s: %w", tmp, err)
	}
	if err := os.MkdirAll(tmp, 0755); err != nil {
		return fmt.Errorf("creating %s: %w", tmp, err)
	}
	if err := copyUnits(inst.QuadletStageDir(), tmp, units); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return fmt.Errorf("creating %s: %w", root, err)
	}
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("removing old units: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		return fmt.Errorf("installing units: %w", err)
	}
	return nil
}

// reloadAndVerify runs daemon-reload and checks that Quadlet generated every
// service the stack's files define.
func reloadAndVerify(ctx context.Context, units []quadletUnit) error {
	if err := systemctlUser(ctx, "daemon-reload"); err != nil {
		return err
	}
	var services []string
	for _, u := range units {
		services = append(services, u.service())
	}
	out, err := systemd.UserCommand(ctx, "systemctl", append([]string{"--user", "show", "-p", "LoadState", "--value"}, services...)...).Output()
	if err != nil {
		return fmt.Errorf("reading unit state: %w", err)
	}
	states := strings.Fields(string(out))
	for i, svc := range services {
		if i >= len(states) || states[i] != "loaded" {
			return fmt.Errorf("quadlet did not generate %s", svc)
		}
	}
	return nil
}

// restartQuadlet rebuilds or pulls images first, then restarts the stack's
// containers, pods and kube units.
func restartQuadlet(ctx context.Context, units []quadletUnit) error {
	var rebuild []string
	for _, u := range units {
		if u.rebuild() {
			rebuild = append(rebuild, u.service())
		}
	}
	if len(rebuild) > 0 {
		if err := systemctlUser(ctx, append([]string{"restart"}, rebuild...)...); err != nil {
			return err
		}
	}
	return systemctlUser(ctx, append([]string{"restart"}, mainServices(units)...)...)
}

// checkUnitCollisions refuses units whose service another Quadlet file of the
// user already generates: another stack's (stacks "mail" and "mail-web" may
// both ship mail-web.container), Caddy's herald-caddy, or a hand-written unit
// such as the stalwart.container a stack is meant to replace. Quadlet would
// silently keep only one of the two.
func checkUnitCollisions(stackName string, units []quadletUnit) error {
	quadletDir, err := systemd.QuadletDir()
	if err != nil {
		return err
	}
	root, err := QuadletRoot()
	if err != nil {
		return err
	}
	own := filepath.Join(root, stackName)
	want := map[string]string{} // service → this stack's file
	for _, u := range units {
		want[u.service()] = u.file
	}
	var errs []error
	walkErr := filepath.WalkDir(quadletDir, func(path string, e os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if e.IsDir() {
			if path == own {
				return filepath.SkipDir // this stack's installed units are replaced, not collided with
			}
			return nil
		}
		ext := filepath.Ext(e.Name())
		if serviceSuffix[ext] == "" {
			return nil
		}
		other := quadletUnit{file: e.Name(), name: strings.TrimSuffix(e.Name(), ext), ext: ext}
		if file, clash := want[other.service()]; clash {
			errs = append(errs, fmt.Errorf("%s generates %s, which %s already does; rename one of them", file, other.service(), path))
		}
		return nil
	})
	if walkErr != nil {
		return fmt.Errorf("scanning %s for unit collisions: %w", quadletDir, walkErr)
	}
	return errors.Join(errs...)
}

func systemctlUser(ctx context.Context, args ...string) error {
	out, err := systemd.UserCommand(ctx, "systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// upQuadlet is the Quadlet runtime's part of a deploy, run after the source is
// in place. Every check runs before the installed units change.
func (d *Deployer) upQuadlet(ctx context.Context, u ui.UI, stackName string, stack config.Stack, inst Instance) error {
	var units []quadletUnit
	if err := runStep(u, "Quadlet files", func() error {
		var err error
		units, err = checkQuadletFiles(inst.RepoDir(), stackName)
		if err != nil {
			return err
		}
		if err := checkUnitCollisions(stackName, units); err != nil {
			return err
		}
		return stageQuadlet(ctx, d.Logger, inst, units)
	}); err != nil {
		return err
	}
	u.Step("Secrets")
	n, err := d.deliverQuadletSecrets(ctx, stackName, stack.Secrets)
	if err != nil {
		u.StepFail(err)
		return err
	}
	u.StepDone(fmt.Sprintf("%d podman", n))
	if err := runStep(u, "Install units", func() error { return installQuadlet(ctx, inst, stackName, units) }); err != nil {
		return err
	}
	if err := runStep(u, "Reload systemd", func() error { return reloadAndVerify(ctx, units) }); err != nil {
		return err
	}
	return runStep(u, "Restart", func() error { return restartQuadlet(ctx, units) })
}

// downQuadlet stops the stack's services and uninstalls its units. Volumes
// and Podman secrets stay: they hold data a redeploy needs.
func (d *Deployer) downQuadlet(ctx context.Context, u ui.UI, stackName string, removeVolumes bool) error {
	if removeVolumes {
		return errors.New("herald does not remove Quadlet volumes; remove them with podman volume rm")
	}
	root, err := QuadletRoot()
	if err != nil {
		return err
	}
	target := filepath.Join(root, stackName)
	units, err := listQuadletUnits(target)
	if err != nil {
		return err
	}
	if len(units) == 0 {
		return nil
	}
	return runStep(u, "Stop units", func() error {
		if services := mainServices(units); len(services) > 0 {
			if err := systemctlUser(ctx, append([]string{"stop"}, services...)...); err != nil {
				return err
			}
		}
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("removing units: %w", err)
		}
		d.Logger.Info("quadlet units removed", "stack", stackName)
		return systemctlUser(ctx, "daemon-reload")
	})
}
