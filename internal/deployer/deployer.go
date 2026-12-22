package deployer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nogo/herald/internal/compose"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/git"
	"github.com/nogo/herald/internal/runner"
	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/ui"
)

// Deployer executes stack deploys.
type Deployer struct {
	Config  *config.Live
	Secrets *secrets.Store
	Logger  *slog.Logger
	DataDir string // path to herald data dir (e.g. /etc/herald); IaC repo lives at DataDir/repo
	UI      ui.UI  // optional; nil defaults to ui.Nop()
	// Quadlet performs the root steps of a Quadlet deploy; nil fails Quadlet
	// stacks with a message to install the helper.
	Quadlet QuadletRuntime
	// Native performs the root steps of a native deploy; nil fails native
	// stacks the same way.
	Native NativeRuntime

	// Limiter bounds actual concurrent deployment work, whether a webhook or
	// the maintenance pass dispatched it. Daemon
	// callers set it; CLI callers (herald deploy/sync, which never run deploys
	// concurrently) leave it nil and DeployAsync runs unbounded.
	Limiter *Limiter

	queues sync.Map // string → *stackQueue
	wg     sync.WaitGroup
}

func (d *Deployer) ui() ui.UI {
	if d.UI != nil {
		return d.UI
	}
	return ui.Nop()
}

// stackQueue serialises the async deploys of one stack: one runs, at most one
// waits.
type stackQueue struct {
	run sync.Mutex // held by the running deploy

	mu      sync.Mutex // guards waiting
	waiting *asyncDeploy
}

// asyncDeploy is one submitted deploy. ref is guarded by its queue's mu until
// the deploy starts; err may be read once done is closed.
type asyncDeploy struct {
	ref  string
	done chan struct{}
	err  error
}

// wait returns the deploy's result, or ctx's error if that ends first.
func (a *asyncDeploy) wait(ctx context.Context) error {
	select {
	case <-a.done:
		return a.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// start takes the waiting deploy off the queue and returns the ref to deploy.
func (q *stackQueue) start() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	ref := q.waiting.ref
	q.waiting = nil
	return ref
}

// DeployAsync submits a deploy and returns at once; wait blocks for its result.
// Deploys of one stack run one at a time. A deploy that is still waiting for
// its turn takes a further request in: it then deploys the newest ref, and both
// callers get its result.
func (d *Deployer) DeployAsync(stackName, ref string) (wait func(context.Context) error) {
	v, _ := d.queues.LoadOrStore(stackName, &stackQueue{})
	q := v.(*stackQueue)

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting != nil {
		d.Logger.Info("deploy already waiting, joining it", "stack", stackName)
		q.waiting.ref = ref
		return q.waiting.wait
	}
	a := &asyncDeploy{ref: ref, done: make(chan struct{})}
	q.waiting = a

	d.wg.Go(func() {
		defer close(a.done)
		q.run.Lock()
		defer q.run.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()

		if d.Limiter != nil {
			release, err := d.Limiter.Acquire(ctx)
			if err != nil {
				q.start()
				a.err = fmt.Errorf("deploy not started: %w", err)
				d.Logger.Info("deploy not started", "stack", stackName, "error", err)
				return
			}
			defer release()
		}

		if a.err = d.Deploy(ctx, stackName, q.start()); a.err != nil {
			d.Logger.Error("deploy failed", "stack", stackName, "error", a.err)
		}
	})
	return a.wait
}

// Wait blocks until all in-progress deploys finish.
func (d *Deployer) Wait() {
	d.wg.Wait()
}

// effectiveRef returns the git ref to use for a deploy.
// override takes precedence; otherwise stack.Tag (as refs/tags/<tag>) or stack.Branch.
func effectiveRef(stack config.Stack, override string) string {
	if override != "" {
		return override
	}
	if stack.Tag != "" {
		return "refs/tags/" + stack.Tag
	}
	return stack.Branch
}

// Deploy executes a full deploy for the named stack.
func (d *Deployer) Deploy(ctx context.Context, stackName, ref string) error {
	cfg := d.Config.Load()
	stack, ok := cfg.Stacks[stackName]
	if !ok {
		return fmt.Errorf("stack %q not found in config", stackName)
	}

	u := d.ui()
	start := time.Now()
	var deployErr error
	defer func() {
		u.Done(stackName, deployErr, time.Since(start))
	}()

	step := func(name string, fn func() error) error { return runStep(u, name, fn) }

	// Pre-flight: check for missing required secrets.
	deployErr = step("Preflight", func() error {
		missing, err := d.Secrets.MissingRequired(stack.Secrets)
		if err != nil {
			return fmt.Errorf("checking secrets: %w", err)
		}
		if len(missing) > 0 {
			return fmt.Errorf("missing secrets (use `herald secret set <key>`): %s",
				strings.Join(missing, ", "))
		}
		return nil
	})
	if deployErr != nil {
		return deployErr
	}

	inst := StackInstance(cfg, stackName)
	deployDir := inst.Dir
	d.Logger.Info("deploy started", "stack", stackName, "dir", deployDir)

	if err := os.MkdirAll(deployDir, 0755); err != nil {
		deployErr = fmt.Errorf("creating deploy dir: %w", err)
		return deployErr
	}

	if stack.IsNative() {
		if deployErr = d.upNative(ctx, u, stackName, stack, inst); deployErr != nil {
			return deployErr
		}
		inst.recordRef("native", stack.Native.SHA256)
		inst.recordConfig(stack)
		d.Logger.Info("deploy complete", "stack", stackName, "duration", time.Since(start).Round(time.Millisecond))
		return nil
	}

	// Source resolution: git clone/fetch for repo stacks, symlink for path stacks.
	if stack.Repo != "" {
		gitRef := effectiveRef(stack, ref)
		deployErr = step(fmt.Sprintf("Git sync (%s)", gitRef), func() error {
			return d.gitSync(ctx, inst.RepoDir(), stack, gitRef)
		})
	} else {
		deployErr = step("Symlink source", func() error {
			return d.symlinkSource(deployDir, stack)
		})
	}
	if deployErr != nil {
		return deployErr
	}

	if stack.IsQuadlet() {
		if deployErr = d.upQuadlet(ctx, u, stackName, stack, inst); deployErr != nil {
			return deployErr
		}
		d.recordDeploy(inst, stack, ref)
		d.Logger.Info("deploy complete", "stack", stackName, "duration", time.Since(start).Round(time.Millisecond))
		return nil
	}

	// Verify env_file exists if configured.
	if stack.EnvFile != "" {
		if _, err := os.Stat(stack.EnvFile); err != nil {
			deployErr = fmt.Errorf("env_file %q not found", stack.EnvFile)
			return deployErr
		}
	}

	// Resolve secrets + write env + write docker secrets.
	var dockerSecrets map[string]string
	deployErr = runStepDetail(u, "Secrets", func() (string, error) {
		envVars, ds, err := d.Secrets.Resolve(stack.Secrets)
		if err != nil {
			return "", fmt.Errorf("resolving secrets: %w", err)
		}
		dockerSecrets = ds
		if len(envVars)+len(dockerSecrets) > 0 {
			d.Logger.Info("secrets resolved",
				"stack", stackName,
				"env_keys", slices.Sorted(maps.Keys(envVars)),
				"docker_secret_keys", slices.Sorted(maps.Keys(dockerSecrets)),
			)
		}

		deployRoot, err := os.OpenRoot(deployDir)
		if err != nil {
			return "", fmt.Errorf("opening deploy root: %w", err)
		}
		defer deployRoot.Close()

		iacRepoDir := config.DataDir(d.DataDir).Repo()
		merged, err := BuildEnvMap(stack.ConfigFile, iacRepoDir, envVars, d.Logger)
		if err != nil {
			return "", fmt.Errorf("building env map: %w", err)
		}
		if err := compose.WriteEnvFile(deployRoot, merged); err != nil {
			return "", fmt.Errorf("writing .env: %w", err)
		}

		if len(dockerSecrets) > 0 {
			if err := WriteDockerSecrets(inst.SecretsDir(), dockerSecrets); err != nil {
				return "", err
			}
		}

		return fmt.Sprintf("%d env, %d docker", len(envVars), len(dockerSecrets)), nil
	})
	if deployErr != nil {
		return deployErr
	}

	composeFile, err := inst.ComposeFile(stack)
	if err != nil {
		deployErr = fmt.Errorf("finding compose file: %w", err)
		return deployErr
	}

	deployErr = up(ctx, inst, upSpec{
		StackName:      stackName,
		Domain:         stack.Domain,
		ComposeFile:    composeFile,
		EnvFile:        stack.EnvFile,
		DockerSecrets:  dockerSecrets,
		Service:        stack.Service,
		Port:           stack.Port,
		Upstream:       stack.Upstream,
		InlineOverride: stack.Override,
		FromAppRepo:    stack.Repo != "",
	}, d.Logger, u)
	if deployErr != nil {
		return deployErr
	}

	// Post-deploy hook.
	if stack.UpdateScript != "" {
		deployErr = step("Post-deploy hook", func() error {
			return d.runPostDeployHook(ctx, stackName, stack, deployDir, composeFile)
		})
		if deployErr != nil {
			return deployErr
		}
	}

	d.recordDeploy(inst, stack, ref)
	d.Logger.Info("deploy complete", "stack", stackName, "duration", time.Since(start).Round(time.Millisecond))
	return nil
}

// recordDeploy writes the stamps of a successful deploy. Repo stacks record
// their own HEAD; path stacks record the IaC repo commit they were deployed
// from, so a later pass can detect whether the stack's subtree changed. The
// config fingerprint sits alongside: the ref only tracks source movement, the
// fingerprint tracks config.yml, which is what a domain change edits.
func (d *Deployer) recordDeploy(inst Instance, stack config.Stack, ref string) {
	if stack.Repo != "" {
		deployRef := effectiveRef(stack, ref)
		if commit, err := readDeployedCommit(inst.RepoDir()); err == nil {
			inst.recordRef(deployRef, commit)
		}
	} else {
		iacRepoDir := config.DataDir(d.DataDir).Repo()
		if commit, err := readDeployedCommit(iacRepoDir); err == nil {
			inst.recordRef("path", commit)
		}
	}
	inst.recordConfig(stack)
}

// readDeployedCommit returns the short HEAD commit hash of the given repo dir.
func readDeployedCommit(repoDir string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := git.CmdWithAuth(ctx, "", repoDir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// gitSync clones the repo into repoDir on first deploy or fetch+reset on subsequent ones.
func (d *Deployer) gitSync(ctx context.Context, repoDir string, stack config.Stack, ref string) error {
	d.Logger.Info("git sync", "repo", stack.Repo, "ref", ref)
	return git.CloneOrFetch(ctx, d.Config.Load().Server.GithubToken, repoDir, git.RepoURL(stack.Repo), ref)
}

// symlinkSource creates <deployDir>/repo as a symlink pointing to <iacRepoDir>/<stack.Path>.
// If the symlink already exists and points to the right place, it is a no-op.
// If it points elsewhere (stale), it is removed and recreated.
func (d *Deployer) symlinkSource(deployDir string, stack config.Stack) error {
	iacRepoDir := config.DataDir(d.DataDir).Repo()
	target := filepath.Join(iacRepoDir, stack.Path)

	if _, err := os.Stat(target); err != nil {
		return fmt.Errorf("path %q not found in IaC repo", stack.Path)
	}

	repoLink := Instance{Dir: deployDir}.RepoDir()

	// If symlink already points to the right place, skip.
	if existing, err := os.Readlink(repoLink); err == nil {
		if existing == target {
			return nil
		}
		// Stale symlink: remove and recreate.
		if err := os.Remove(repoLink); err != nil {
			return fmt.Errorf("removing stale repo symlink: %w", err)
		}
	}

	if err := os.Symlink(target, repoLink); err != nil {
		return fmt.Errorf("creating repo symlink: %w", err)
	}
	d.Logger.Info("symlinked IaC path", "path", stack.Path, "target", target)
	return nil
}

// runPostDeployHook runs stack.UpdateScript as a post-deploy hook after compose up.
// The script path is resolved relative to the IaC repo root.
func (d *Deployer) runPostDeployHook(ctx context.Context, stackName string, stack config.Stack, deployDir, composeFile string) error {
	scriptPath := filepath.Join(config.DataDir(d.DataDir).Repo(), stack.UpdateScript)
	if _, err := os.Stat(scriptPath); err != nil {
		return fmt.Errorf("update script %q not found in IaC repo", stack.UpdateScript)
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

// Down stops and removes the containers for the named stack.
// If removeVolumes is true, named volumes are also removed.
func (d *Deployer) Down(ctx context.Context, stackName string, removeVolumes bool) error {
	u := d.ui()
	start := time.Now()
	var downErr error
	defer func() {
		u.Done(stackName, downErr, time.Since(start))
	}()

	cfg := d.Config.Load()
	stack, ok := cfg.Stacks[stackName]
	if !ok {
		downErr = fmt.Errorf("stack %q not found in config", stackName)
		return downErr
	}
	if stack.IsQuadlet() {
		downErr = d.downQuadlet(ctx, u, stackName, removeVolumes)
		return downErr
	}
	if stack.IsNative() {
		if removeVolumes {
			downErr = errors.New("a native stack has no volumes; its state stays in /var/lib/private/herald-" + stackName)
			return downErr
		}
		downErr = d.downNative(ctx, u, stackName)
		return downErr
	}
	inst := StackInstance(cfg, stackName)
	composeFile, err := inst.ComposeFile(stack)
	if err != nil {
		downErr = err
		return downErr
	}
	cctx := inst.composeContext(composeFile)

	args := cctx.BaseArgs()
	args = append(args, "--progress", "plain", "down", "--remove-orphans")
	if removeVolumes {
		args = append(args, "--volumes")
	}

	u.Step("Compose down")
	d.Logger.Info("compose down", "stack", stackName, "remove_volumes", removeVolumes)
	sw := u.StreamWriter()
	downErr = runner.RunCmdStream(ctx, d.Logger, cctx.WorkDir, sw, sw, "docker", args...)
	if downErr != nil {
		ui.FlushStreamWriter(u)
		u.StepFail(downErr)
		return downErr
	}
	ui.FlushStreamWriter(u)
	u.StepDone("")
	return nil
}

// composeFilterWriter drops per-layer pull chatter (`<hex> Pulling fs layer`,
// Waiting, Downloading, Extracting, Pull complete, …) from docker compose's
// `--progress plain` output. Image/Network/Volume/Container lines pass through.
type composeFilterWriter struct {
	w   io.Writer
	buf []byte
}

func (f *composeFilterWriter) Write(p []byte) (int, error) {
	// In daemon context the UI is ui.Nop(), whose StreamWriter() returns nil; there
	// is no stream to forward to, so discard. Never deref a nil w (was a SIGSEGV).
	if f.w == nil {
		return len(p), nil
	}
	f.buf = append(f.buf, p...)
	for {
		idx := bytes.IndexByte(f.buf, '\n')
		if idx < 0 {
			break
		}
		line := f.buf[:idx]
		f.buf = f.buf[idx+1:]
		if skipComposeLine(line) {
			continue
		}
		if _, err := f.w.Write(append(append([]byte{}, line...), '\n')); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

func (f *composeFilterWriter) Flush() {
	if f.w != nil && len(f.buf) > 0 && !skipComposeLine(f.buf) {
		f.w.Write(append(f.buf, '\n'))
	}
	f.buf = f.buf[:0]
}

func skipComposeLine(line []byte) bool {
	s := bytes.TrimSpace(line)
	if len(s) < 12 {
		return false
	}
	// Layer progress lines start with a short hex id followed by a space.
	i := 0
	for i < len(s) && i < 16 && isHex(s[i]) {
		i++
	}
	if i < 8 || i >= len(s) || s[i] != ' ' {
		return false
	}
	rest := s[i+1:]
	for _, prefix := range layerNoisePrefixes {
		if bytes.HasPrefix(rest, prefix) {
			return true
		}
	}
	return false
}

var layerNoisePrefixes = [][]byte{
	[]byte("Pulling fs layer"),
	[]byte("Waiting"),
	[]byte("Downloading"),
	[]byte("Verifying Checksum"),
	[]byte("Download complete"),
	[]byte("Extracting"),
	[]byte("Pull complete"),
	[]byte("Already exists"),
}

func isHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}
