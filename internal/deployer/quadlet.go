package deployer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nogo/herald/internal/helper"
)

// A Quadlet stack runs under rootful Podman without a user namespace: its
// containers run as the stack's own system user, herald-<stack>, with no
// capabilities. The daemon checks the stack's Quadlet files and runs
// Quadlet's dry run over a staged copy; the root helper checks every unit
// again, renders it with the keys that confine it, creates the user, stores
// the stack's secrets and restarts the system services. A container escape
// therefore reaches one stack's user, not root, the herald user or the others.

// RootHelper is the root half of a deploy. *helper.Client implements it.
type RootHelper interface {
	MayDeploy(ctx context.Context, stack string) error
	PrepareQuadlet(ctx context.Context, in helper.QuadletApply) error
	ApplyQuadlet(ctx context.Context, in helper.QuadletApply) error
	DownQuadlet(ctx context.Context, stack string) error
	UploadNative(ctx context.Context, stack string, binary io.Reader) (string, error)
	ApplyNative(ctx context.Context, in helper.NativeApply) error
	DownNative(ctx context.Context, stack string) error
}

// quadletGenerators are the places distributions install the Quadlet
// generator, tried in order. The dry-run check uses the first that exists.
var quadletGenerators = []string{
	"/usr/lib/systemd/system-generators/podman-system-generator",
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
	".pod":       "-pod.service",
	".build":     "-build.service",
	".image":     "-image.service",
	".network":   "-network.service",
	".volume":    "-volume.service",
}

// rootfulExt are the Quadlet file types the helper installs. A rootful
// .build runs its steps as root; pods and images are not checked yet.
var rootfulExt = []string{".container", ".network", ".volume"}

func (u quadletUnit) service() string { return u.name + serviceSuffix[u.ext] }

// main reports whether the unit is something herald starts and stops: a
// container or pod. Networks and volumes are pulled in as dependencies.
func (u quadletUnit) main() bool {
	return u.ext == ".container" || u.ext == ".pod"
}

// QuadletServices lists the systemd services of a stack's installed Quadlet
// units (from .container files), sorted. The helper installs them
// world-readable under /etc/containers/systemd/herald/<stack>, so the daemon
// reads them without asking. It returns nil and no error when the stack's
// units do not exist.
func QuadletServices(stackName string) ([]string, error) {
	units, err := listQuadletUnits(filepath.Join(helper.DefaultQuadletDir, stackName))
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
// installed, with messages that say what to fix. The helper checks names and
// secret keys again: these checks help the operator, the helper's protect
// the server.
func checkQuadletFiles(dir, stackName string) ([]quadletUnit, error) {
	units, err := listQuadletUnits(dir)
	if err != nil {
		return nil, err
	}
	if len(units) == 0 {
		return nil, fmt.Errorf("no Quadlet files (.container, .network, .volume) in %s", dir)
	}
	services := map[string]string{}
	for _, u := range units {
		if !slices.Contains(rootfulExt, u.ext) {
			return nil, fmt.Errorf("%s: herald runs Quadlet stacks under rootful Podman and takes .container, .network and .volume files only", u.file)
		}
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

// stageQuadlet copies the units from src into the empty directory stage and runs
// the Quadlet generator over it alone. A rejected file fails here, before the
// installed units change.
func stageQuadlet(ctx context.Context, logger *slog.Logger, src, stage string, units []quadletUnit) error {
	if err := copyUnits(src, stage, units); err != nil {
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
	cmd := exec.CommandContext(ctx, gen, "-dryrun")
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+stage)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("quadlet rejected the units: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// readUnits returns the content of each unit file in dir. The helper gets
// contents, never paths.
func readUnits(dir string, units []quadletUnit) (map[string]string, error) {
	out := make(map[string]string, len(units))
	for _, u := range units {
		data, err := os.ReadFile(filepath.Join(dir, u.file))
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", u.file, err)
		}
		out[u.file] = string(data)
	}
	return out, nil
}

func (d *Deployer) rootHelper() (RootHelper, error) {
	if d.Helper == nil {
		return nil, helper.ErrNoHelper
	}
	return d.Helper, nil
}

// checkQuadlet checks the units and has the helper check them again and pull
// their images, while the installed ones run.
func (r *deployment) checkQuadlet(ctx context.Context) (func(context.Context) error, error) {
	rt, err := r.d.rootHelper()
	if err != nil {
		return nil, err
	}
	src, stage := filepath.Join(r.serverRepo(), r.stack.Path), r.inst.next().Dir
	in := helper.QuadletApply{Stack: r.name, Secrets: r.stack.Secrets, AllowPrivate: r.stack.AllowPrivate, Limits: r.stack.Limits}
	if err := r.step("Quadlet files", func() error {
		units, err := checkQuadletFiles(src, r.name)
		if err != nil {
			return err
		}
		if err := stageQuadlet(ctx, r.d.Logger, src, stage, units); err != nil {
			return err
		}
		if in.Units, err = readUnits(stage, units); err != nil {
			return err
		}
		return helper.CheckQuadlet(r.name, in.Units)
	}); err != nil {
		return nil, err
	}
	if err := r.step("Pull images", func() error { return rt.PrepareQuadlet(ctx, in) }); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		if err := r.step("Place files", func() error { _, err := r.placeLink(); return err }); err != nil {
			return err
		}
		return r.step("Apply as "+helper.StackUser(r.name), func() error { return rt.ApplyQuadlet(ctx, in) })
	}, nil
}
