package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogo/herald/internal/caddy"
	"github.com/nogo/herald/internal/compose"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/git"
	"github.com/nogo/herald/internal/runner"
	"github.com/nogo/herald/internal/ui"
)

// checkCompose prepares a compose stack completely in inst.next(), images
// included, while the old version runs.
func (r *deployment) checkCompose(ctx context.Context) (func(context.Context) error, error) {
	next := r.inst.next()
	var commit string // of a repo stack
	if r.stack.Repo != "" {
		if err := r.step("Git sync ("+r.ref+")", func() (err error) {
			commit, err = r.fetchNext(ctx, next)
			return err
		}); err != nil {
			return nil, err
		}
		r.rec.Attempt.Version = r.ref + "@" + commit[:min(7, len(commit))]
	} else if err := os.Symlink(filepath.Join(r.serverRepo(), r.stack.Path), next.RepoDir()); err != nil {
		return nil, fmt.Errorf("linking the source: %w", err)
	}

	var env, dockerSecrets map[string]string
	if err := r.stepDetail("Secrets", func() (string, error) {
		secretEnv, files, err := r.d.Secrets.Resolve(r.stack.Secrets)
		if err != nil {
			return "", fmt.Errorf("resolving secrets: %w", err)
		}
		dockerSecrets = files
		for name, value := range secretEnv {
			secretEnv[name] = compose.QuoteEnv(value)
		}
		if env, err = BuildEnvMap(r.stack.ConfigFile, r.serverRepo(), secretEnv, r.d.Logger); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d env, %d docker", len(secretEnv), len(files)), writeSecrets(next, env, files)
	}); err != nil {
		return nil, err
	}

	composeFile, err := next.ComposeFile(r.stack)
	if err != nil {
		return nil, err
	}
	if r.stack.Repo != "" {
		// Whoever can push to the app repo controls this file. A path stack comes
		// from the server repo, which is trusted like root.
		if err := r.step("Host access check", func() error { return r.checkHostAccess(ctx, next, composeFile) }); err != nil {
			return nil, err
		}
	}
	if err := r.step("Compose override", func() error { return r.writeOverride(next, composeFile, dockerSecrets) }); err != nil {
		return nil, err
	}
	if err := r.step("Pull images", func() error {
		services, err := servicesToPull(ctx, next, composeFile)
		if err != nil || len(services) == 0 {
			return err
		}
		return r.compose(ctx, next, composeFile, append([]string{"pull"}, services...)...)
	}); err != nil {
		return nil, err
	}
	if err := r.step("Build images", func() error { return r.compose(ctx, next, composeFile, "build") }); err != nil {
		return nil, err
	}

	return func(ctx context.Context) error {
		return r.applyCompose(ctx, env, dockerSecrets)
	}, nil
}

func (r *deployment) applyCompose(ctx context.Context, env, dockerSecrets map[string]string) error {
	var composeFile string
	var replaced bool
	if err := r.step("Place files", func() (err error) {
		if r.stack.Repo != "" {
			replaced, err = r.placeClone(ctx)
		} else {
			replaced, err = r.placeLink()
		}
		if err != nil {
			return err
		}
		if err := writeSecrets(r.inst, env, dockerSecrets); err != nil {
			return err
		}
		if composeFile, err = r.inst.ComposeFile(r.stack); err != nil {
			return err
		}
		return r.writeOverride(r.inst, composeFile, dockerSecrets)
	}); err != nil {
		return err
	}
	if r.stack.Repo != "" {
		// Again: this directory also holds what the app's containers left in it,
		// such as a link where the compose file mounts a directory.
		if err := r.step("Host access check", func() error { return r.checkHostAccess(ctx, r.inst, composeFile) }); err != nil {
			return err
		}
	}
	if err := r.step("Compose up", func() error {
		if err := caddy.EnsureNetwork(ctx, r.d.Logger); err != nil {
			return fmt.Errorf("ensuring caddy network: %w", err)
		}
		args := []string{"up", "-d", "--remove-orphans"}
		if replaced {
			// The files moved behind the same paths. Compose sees no change and
			// would leave containers on the old ones.
			args = append(args, "--force-recreate")
		}
		return r.compose(ctx, r.inst, composeFile, args...)
	}); err != nil {
		return err
	}
	if r.stack.UpdateScript == "" {
		return nil
	}
	return r.step("Post-deploy hook", func() error {
		return r.d.runPostDeployHook(ctx, r.name, r.stack, r.inst.Dir, composeFile)
	})
}

// isClone reports whether dir is a git clone, and not a link to one.
func isClone(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	info, err = os.Lstat(filepath.Join(dir, ".git"))
	return err == nil && info.IsDir()
}

// fetchNext clones the wanted commit into next and returns its full hash. It does
// not fetch into the running app's clone: the app may have mounted that one, and
// a .git that a container can write to can make git run a program.
func (r *deployment) fetchNext(ctx context.Context, next Instance) (string, error) {
	dir := next.RepoDir()
	if err := git.Clone(ctx, r.cfg.Server.GithubToken, dir, git.RepoURL(r.stack.Repo), r.ref); err != nil {
		return "", err
	}
	return git.Head(ctx, dir)
}

// placeClone gives the running app's clone the files of the new version. It
// changes the clone in place, because a container keeps the directory it mounted.
func (r *deployment) placeClone(ctx context.Context) (replaced bool, err error) {
	live := r.inst.RepoDir()
	if isClone(live) {
		return false, git.Update(ctx, live, r.inst.next().RepoDir())
	}
	if replaced, err = moveAside(live); err != nil {
		return false, err
	}
	if err := os.Rename(r.inst.next().RepoDir(), live); err != nil {
		return false, fmt.Errorf("placing the clone: %w", err)
	}
	return replaced, nil
}

// placeLink points the instance's source at the stack's directory in the server
// repo.
func (r *deployment) placeLink() (replaced bool, err error) {
	target, link := filepath.Join(r.serverRepo(), r.stack.Path), r.inst.RepoDir()
	if existing, err := os.Readlink(link); err == nil && existing == target {
		return false, nil
	}
	if replaced, err = moveAside(link); err != nil {
		return false, err
	}
	if err := os.Symlink(target, link); err != nil {
		return false, fmt.Errorf("linking the source: %w", err)
	}
	return replaced, nil
}

// moveAside frees path. A link goes; a directory is renamed and never deleted,
// because an app may have kept its data in it.
func moveAside(path string) (moved bool, err error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("reading the old source: %w", err)
	case info.Mode().Type() == fs.ModeSymlink:
		err = os.Remove(path)
	default:
		err = os.Rename(path, path+".old-"+time.Now().UTC().Format("20060102-150405"))
	}
	if err != nil {
		return false, fmt.Errorf("moving the old source aside: %w", err)
	}
	return true, nil
}

// writeSecrets writes the .env and the docker secret files of an instance.
func writeSecrets(inst Instance, env, dockerSecrets map[string]string) error {
	root, err := os.OpenRoot(inst.Dir)
	if err != nil {
		return fmt.Errorf("opening deploy root: %w", err)
	}
	defer root.Close()
	if err := compose.WriteEnvFile(root, env); err != nil {
		return fmt.Errorf("writing .env: %w", err)
	}
	if len(dockerSecrets) == 0 {
		return nil
	}
	return WriteDockerSecrets(inst.SecretsDir(), dockerSecrets)
}

func (r *deployment) writeOverride(inst Instance, composeFile string, dockerSecrets map[string]string) error {
	envFiles := []string{inst.EnvFile()}
	if r.stack.EnvFile != "" {
		envFiles = append(envFiles, r.stack.EnvFile)
	}
	data, err := GenerateOverride(OverrideParams{
		DeployDir:      inst.Dir,
		StackName:      r.name,
		Domain:         r.stack.Domain,
		ComposeFile:    composeFile,
		EnvFilePaths:   envFiles,
		DockerSecrets:  dockerSecrets,
		Service:        r.stack.Service,
		Port:           r.stack.Port,
		InternalNet:    inst.InternalNetwork(),
		Upstream:       r.stack.Upstream,
		GatewayIP:      caddy.DockerGatewayIP(),
		InlineOverride: r.stack.Override,
	})
	if err != nil {
		return fmt.Errorf("generating override: %w", err)
	}
	root, err := os.OpenRoot(inst.Dir)
	if err != nil {
		return fmt.Errorf("opening deploy root: %w", err)
	}
	defer root.Close()
	if err := root.WriteFile(filepath.Base(inst.OverrideFile()), data, 0644); err != nil {
		return fmt.Errorf("writing override: %w", err)
	}
	return nil
}

// checkHostAccess refuses an app's compose file that reaches the host. Herald's
// override is left out on purpose: it comes from config.yml and may grant host
// access.
func (r *deployment) checkHostAccess(ctx context.Context, inst Instance, composeFile string) error {
	writable, err := writableMounts(ctx, inst.Project)
	if err != nil {
		return err
	}
	checkout := compose.Checkout{Dir: inst.RepoDir(), ComposeFile: composeFile}
	for _, dir := range writable {
		// inst may be next(), where the running app's directories do not exist.
		if rel, err := filepath.Rel(r.inst.RepoDir(), dir); err == nil && filepath.IsLocal(rel) {
			checkout.Writable = append(checkout.Writable, filepath.Join(inst.RepoDir(), rel))
		}
	}
	// Before compose reads the files: rendering them would already bring what an
	// include finds outside the repo into the app.
	if err := compose.CheckSources(checkout); err != nil {
		return err
	}
	cctx := inst.composeContext(composeFile)
	cctx.OverrideFile = ""
	out, err := renderCompose(ctx, cctx)
	if err != nil {
		return err
	}
	return compose.CheckHostAccess(out, checkout)
}

// writableMounts lists the host directories that running containers of a project
// have mounted and can write to.
func writableMounts(ctx context.Context, project string) ([]string, error) {
	out, err := exec.CommandContext(ctx, "docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+project).Output()
	if err != nil {
		return nil, fmt.Errorf("listing the stack's containers: %w", err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	args := append([]string{"inspect", "--format", `{{range .Mounts}}{{if and .RW (eq .Type "bind")}}{{println .Source}}{{end}}{{end}}`}, ids...)
	if out, err = exec.CommandContext(ctx, "docker", args...).Output(); err != nil {
		return nil, fmt.Errorf("reading the mounts of the stack's containers: %w", err)
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' }), nil
}

// servicesToPull lists the services whose image compose up would have to pull:
// the ones that are not on this server, and the ones whose pull_policy asks for a
// newer one. `docker compose pull --policy missing` cannot be used for this: it
// counts every :latest image as missing, also one that was built here and has no
// registry to come from.
func servicesToPull(ctx context.Context, inst Instance, composeFile string) ([]string, error) {
	out, err := renderCompose(ctx, inst.composeContext(composeFile))
	if err != nil {
		return nil, err
	}
	var model struct {
		Services map[string]struct {
			Image      string
			Build      json.RawMessage
			PullPolicy string `json:"pull_policy"`
		}
	}
	if err := json.Unmarshal(out, &model); err != nil {
		return nil, fmt.Errorf("reading the rendered compose config: %w", err)
	}
	var pull []string
	for _, name := range slices.Sorted(maps.Keys(model.Services)) {
		s := model.Services[name]
		if s.Image == "" || len(s.Build) > 0 || s.PullPolicy == "build" {
			continue
		}
		onlyMissing := slices.Contains([]string{"", "missing", "if_not_present", "never"}, s.PullPolicy)
		if onlyMissing && exec.CommandContext(ctx, "docker", "image", "inspect", s.Image).Run() == nil {
			continue
		}
		if s.PullPolicy == "never" {
			return nil, fmt.Errorf("service %s: image %s is not on this server, and pull_policy is never", name, s.Image)
		}
		pull = append(pull, name)
	}
	return pull, nil
}

// renderCompose returns the compose files as one JSON model, the way compose up
// will read them.
func renderCompose(ctx context.Context, cctx compose.Context) ([]byte, error) {
	args := append(cctx.BaseArgs(), "config", "--format", "json", "--no-env-resolution")
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = cctx.WorkDir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("rendering compose config: %w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("rendering compose config: %w", err)
	}
	return out, nil
}

// compose runs one docker compose command for an instance. Its output goes to
// the UI, or in the daemon, which has none, to the log.
func (r *deployment) compose(ctx context.Context, inst Instance, composeFile string, args ...string) error {
	cctx := inst.composeContext(composeFile)
	args = append(append(cctx.BaseArgs(), "--progress", "plain"), args...)
	stream := r.ui.StreamWriter()
	if stream == nil {
		return runner.RunCmd(ctx, r.d.Logger, cctx.WorkDir, "docker", args...)
	}
	sw := &composeFilterWriter{w: stream}
	err := runner.RunCmdStream(ctx, r.d.Logger, cctx.WorkDir, sw, sw, "docker", args...)
	sw.Flush()
	ui.FlushStreamWriter(r.ui)
	return err
}

// runPostDeployHook runs stack.UpdateScript as a post-deploy hook after compose up.
// The script path is resolved relative to the server repo root.
func (d *Deployer) runPostDeployHook(ctx context.Context, stackName string, stack config.Stack, deployDir, composeFile string) error {
	scriptPath := filepath.Join(config.DataDir(d.DataDir).Repo(), stack.UpdateScript)
	if _, err := os.Stat(scriptPath); err != nil {
		return fmt.Errorf("update script %q not found in server repo", stack.UpdateScript)
	}

	env := append(os.Environ(),
		"STACK_NAME="+stackName,
		"STACK_DIR="+deployDir,
		"STACK_DOMAIN="+stack.Domain,
		"COMPOSE_FILE="+composeFile,
		"COMPOSE_OVERRIDE_FILE="+Instance{Dir: deployDir}.OverrideFile(),
	)

	d.Logger.Info("running post-deploy hook", "stack", stackName, "script", scriptPath)

	cmd := exec.CommandContext(ctx, "/bin/bash", "-euo", "pipefail", scriptPath)
	cmd.Dir = deployDir
	cmd.Env = env

	sw := d.ui().StreamWriter()
	if sw != nil {
		cmd.Stdout = sw
		cmd.Stderr = sw
		err := cmd.Run()
		ui.FlushStreamWriter(d.ui())
		return err
	}
	return runner.RunExecCmd(ctx, d.Logger, cmd)
}

// resolveComposePath returns an absolute path to the compose file.
// If the compose field is already absolute, use it directly.
// Otherwise, resolve relative to the repo directory.
func resolveComposePath(composeField, repoDir string) string {
	if filepath.IsAbs(composeField) {
		return composeField
	}
	return filepath.Join(repoDir, composeField)
}
