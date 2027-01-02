package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nogo/herald/internal/atomicfile"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
)

// Keep operator commands separate from diagnostics, including Docker stderr.
type runtimeFailure struct {
	cause, command string
}

func (e *runtimeFailure) Error() string { return e.cause }

var journalCommand = regexp.MustCompile(`^sudo journalctl -u [a-zA-Z0-9_.-]+[.]service( -u [a-zA-Z0-9_.-]+[.]service)*$`)

// Only the helper uses the log hint in its wire format.
func helperError(err error) error {
	if err == nil {
		return nil
	}
	cause, command, found := strings.Cut(err.Error(), helper.OutputHint)
	if found && journalCommand.MatchString(command) {
		return &runtimeFailure{strings.TrimRight(cause, "\n; "), command}
	}
	return err
}

// apply starts one resolved version. The files come from the approved commit.
// previous is the last version that ran. fresh starts every container anew.
func (s server) apply(ctx context.Context, name string, spec stack, version, previous string, fresh bool) error {
	switch spec.Runtime {
	case "": // only a route
		return nil
	case "podman":
		return s.podman(ctx, name, version)
	case "native":
		return s.native(ctx, name, spec)
	case "quadlet":
		units, err := s.units(ctx, name, version, spec)
		if err != nil {
			return err
		}
		return s.quadlet(ctx, helper.QuadletApply{Stack: name, Units: units, Secrets: spec.Secrets, Fresh: fresh})
	}
	definition, err := s.composeFile(ctx, spec)
	if err != nil {
		return err
	}
	var image string
	if spec.Repo != "" {
		s.say(name, "building the image")
		image, err = s.build(ctx, name, version, spec)
		if err != nil {
			return err
		}
		definition = strings.ReplaceAll(definition, "@IMAGE@", image)
	}
	if err := s.compose(ctx, name, definition, image, spec, fresh); err != nil {
		return err
	}
	s.pruneImages(ctx, name, version, previous)
	return nil
}

// docker runs Docker's command line. The worker's home belongs to root, so
// Docker and Buildx need another place for their state. Without it, a build
// fails as soon as Docker asks a registry about the base image.
func (s server) docker(ctx context.Context, args ...string) *exec.Cmd {
	c := command(ctx, "docker", args...)
	c.Env = append(c.Env, "DOCKER_CONFIG="+filepath.Join(s.dir, "docker"), "BUILDX_CONFIG="+filepath.Join(s.dir, "buildx"))
	return c
}

// maxReply leaves room in a record for the cause and the next command.
const maxReply = maxReason / 2

// reply keeps the end of what Docker prints about a command.
type reply []byte

func (r *reply) Write(p []byte) (int, error) {
	*r = append(*r, p...)
	*r = slices.Delete(*r, 0, max(0, len(*r)-64<<10))
	return len(p), nil
}

// reason is the last line, where Docker says why it failed. The lines above it
// may be output of the app's build. The line can quote a value of compose.yml,
// so the name of a secret replaces its value. The result starts a new line.
func (r reply) reason(secrets map[string]string) string {
	text := strings.TrimSpace(string(r))
	text = strings.TrimSpace(text[strings.LastIndexByte(text, '\n')+1:])
	// The longest value first, because another one can be a part of it.
	names := slices.SortedFunc(maps.Keys(secrets), func(a, b string) int { return len(secrets[b]) - len(secrets[a]) })
	for _, name := range names {
		for line := range strings.Lines(secrets[name]) {
			if line = strings.TrimSpace(line); line != "" {
				text = strings.ReplaceAll(text, line, "${"+name+"}")
			}
		}
	}
	text = strings.TrimPrefix(text, "ERROR: ")
	if text == "" {
		return ""
	}
	if len(text) > maxReply { // the end says more than the start
		text = "..." + strings.ToValidUTF8(text[len(text)-maxReply:], "")
	}
	return "\n" + text
}

// build turns one app commit into a local image. The app supplies the build
// context only. The approved infrastructure supplies all run options, mounts
// and credentials.
func (s server) build(ctx context.Context, name, version string, spec stack) (string, error) {
	// The journal lock allows one build at a time, so any other checkout is from
	// a killed worker. Best effort: a leftover must not block a release.
	leftovers, _ := filepath.Glob(filepath.Join(s.dir, "build-*"))
	for _, dir := range leftovers {
		_ = os.RemoveAll(dir)
	}
	src, err := os.MkdirTemp(s.dir, "build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(src)
	if err := spec.fetch(ctx, version, src); err != nil {
		return "", err
	}
	image := "localhost/herald-" + name + ":" + version
	c := s.docker(ctx, "build", "--tag", image, src)
	c.Dir = src
	var said reply
	c.Stderr = &said
	started := time.Now()
	if err := c.Run(); err != nil {
		return "", s.buildError(ctx, "docker build failed for "+version+said.reason(nil), started)
	}
	return image, nil
}

var buildID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

// buildError names the command that shows the log of the failed build. Docker
// keeps that log, so Herald stores no build output. Best effort: a build that stopped
// before it reached the builder has no log, and an old Buildx cannot list them.
func (s server) buildError(ctx context.Context, cause string, started time.Time) error {
	builds, _ := read(s.docker(ctx, "buildx", "history", "ls", "--filter", "status=error", "--format", "json"), 1<<20)
	line, _, _ := strings.Cut(builds, "\n") // the newest one
	var build struct {
		Ref     string    // BUILDER/NODE/ID
		Created time.Time `json:"created_at"`
	}
	// Buildx's own time filter compares whole seconds. An older log could be the
	// one of another stack.
	if json.Unmarshal([]byte(line), &build) != nil || build.Created.Before(started) || !buildID.MatchString(path.Base(build.Ref)) {
		return errors.New(cause)
	}
	return &runtimeFailure{cause, "sudo docker buildx history logs " + path.Base(build.Ref)}
}

// pruneImages removes the images of older releases. Each commit builds its own
// tag, which docker image prune keeps, so the disk would fill with releases.
// Best effort: a leftover image must not fail a running deployment.
func (s server) pruneImages(ctx context.Context, name string, keep ...string) {
	repo := "localhost/herald-" + name
	tags, err := read(command(ctx, "docker", "image", "ls", "--filter", "reference="+repo, "--format", "{{.Tag}}"), 1<<20)
	if err != nil {
		return
	}
	for tag := range strings.FieldsSeq(tags) {
		if objectPattern.MatchString(tag) && !slices.Contains(keep, tag) {
			_ = command(ctx, "docker", "image", "rm", repo+":"+tag).Run()
		}
	}
}

func (s server) compose(ctx context.Context, name, definition, image string, spec stack, fresh bool) (err error) {
	dir, created, err := s.unpack(ctx, name, spec)
	if err != nil {
		return err
	}
	// Even a failed up can leave containers with live mounts. Only a
	// new directory that never reached up is safe to remove here.
	startedUp := false
	defer func() {
		if created && !startedUp {
			if cleanup := os.RemoveAll(dir); cleanup != nil {
				err = errors.Join(err, fmt.Errorf("removing unused Compose files: %w", cleanup))
			}
		}
	}()
	path := filepath.Join(dir, "compose.yml")
	if err := atomicfile.Write(path, []byte(definition), 0644); err != nil {
		return err
	}
	var secrets map[string]string
	if len(spec.Secrets) > 0 {
		client, err := helper.Dial(s.helperSocket)
		if err != nil {
			return err
		}
		if secrets, err = client.ResolveSecrets(ctx, name, spec.Secrets); err != nil {
			return err
		}
	}
	var said reply
	project := func(args ...string) *exec.Cmd {
		c := s.docker(ctx, append([]string{"compose", "-p", "herald-" + name, "-f", path}, args...)...)
		for k, v := range secrets {
			c.Env = append(c.Env, k+"="+v)
		}
		c.Dir = dir
		said = nil
		c.Stderr = &said
		return c
	}
	// The answer holds the values of the secrets, so it never goes into an error.
	model, err := read(project("config", "--format", "json"), 16<<20)
	if err != nil {
		return errors.New("checking approved compose.yml failed" + said.reason(secrets))
	}
	release, err := s.checkModel(model, dir, image, spec.files)
	if err != nil {
		return err
	}
	up := []string{"up", "--detach", "--remove-orphans", "--wait", "--wait-timeout", "120"}
	if fresh {
		// up alone neither rebuilds an image that exists nor notices a changed file
		// or file secret, and still reports success.
		started := time.Now()
		if err := project("build").Run(); err != nil {
			return s.buildError(ctx, "building an image of compose.yml failed"+said.reason(secrets), started)
		}
		up = append(up, "--force-recreate")
	}
	startedUp = true
	if err := project(up...).Run(); err != nil {
		return composeError("compose up failed"+said.reason(secrets), name)
	}
	if err := s.settled(ctx, name, release); err != nil {
		return err
	}
	s.pruneFiles(name, spec.tree)
	return nil
}

// settled looks again after the start. Compose calls a container without a
// health check ready as soon as it runs, even if it then crashes in a loop.
func (s server) settled(ctx context.Context, name string, release map[string]bool) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(s.settle):
	}
	out, err := read(s.project(ctx, name, "ps", "--all", "--format", "{{.Service}} {{.State}} {{.ExitCode}}"), 1<<20)
	if err != nil {
		return composeError("cannot read the state after the start", name)
	}
	running := false
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != "running" && (f[1] != "exited" || f[2] != "0") {
			return composeError("a service stopped after the start", name)
		}
		if f[1] == "running" && (len(release) == 0 || release[f[0]]) {
			running = true
		}
	}
	if !running && len(release) > 0 {
		return composeError("no service using @IMAGE@ is running after the start", name)
	}
	if !running {
		return composeError("no service is running after the start", name)
	}
	return nil
}

// composeError names the command that shows what the app printed. Herald does
// not read that output, because it may hold secrets.
func composeError(cause, name string) error {
	return &runtimeFailure{cause, "sudo docker compose -p herald-" + name + " logs"}
}

// project addresses running containers by label. It needs neither the compose
// file nor its secrets, so a stack can always be stopped.
func (s server) project(ctx context.Context, name string, args ...string) *exec.Cmd {
	c := s.docker(ctx, append([]string{"compose", "-p", "herald-" + name}, args...)...)
	c.Dir = "/"
	return c
}

func (s server) quadlet(ctx context.Context, in helper.QuadletApply) error {
	client, err := helper.Dial(s.helperSocket)
	if err != nil {
		return err
	}
	if err := client.PrepareQuadlet(ctx, in); err != nil {
		return err
	}
	return helperError(client.ApplyQuadlet(ctx, in))
}

func (s server) podman(ctx context.Context, name, image string) error {
	client, err := helper.Dial(s.helperSocket)
	if err != nil {
		return err
	}
	return helperError(client.ApplyImage(ctx, helper.ImageApply{Stack: name, Image: image}))
}

func (s server) native(ctx context.Context, name string, spec stack) error {
	client, err := helper.Dial(s.helperSocket)
	if err != nil {
		return err
	}
	c := s.git(ctx, "cat-file", "blob", spec.files["app"].object)
	r, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	hash, err := client.UploadNative(ctx, name, r)
	r.Close()
	waitErr := c.Wait()
	if err != nil {
		return err
	}
	if waitErr != nil {
		return errors.New("reading native binary failed")
	}
	return helperError(client.ApplyNative(ctx, helper.NativeApply{Stack: name, Binary: hash, Secrets: spec.Secrets}))
}

func (s server) stop(ctx context.Context, name, runtime string) error {
	switch runtime {
	case "": // only a route, and writeRoutes drops it
		return nil
	case "compose":
		c := s.project(ctx, name, "down")
		var said reply
		c.Stderr = &said
		if err := c.Run(); err != nil {
			return composeError("compose down failed"+said.reason(nil), name)
		}
		return nil
	}
	client, err := helper.Dial(s.helperSocket)
	if err != nil {
		return err
	}
	switch runtime {
	case "podman":
		return client.DownImage(ctx, name)
	case "native":
		return client.DownNative(ctx, name)
	case "quadlet":
		return client.DownQuadlet(ctx, name)
	default:
		return errors.New("unknown recorded runtime")
	}
}

// composeFile returns compose.yml with @IMAGE@ still in it.
func (s server) composeFile(ctx context.Context, spec stack) (string, error) {
	text, err := s.text(ctx, spec, "compose.yml")
	if err == nil && spec.Repo != "" && !strings.Contains(text, "@IMAGE@") {
		err = errors.New("compose.yml needs @IMAGE@")
	}
	return text, err
}

var quadletFile = regexp.MustCompile(`^[^/]+\.(container|network|volume|pod|kube|build|image|artifact)$`)

// units collects the Quadlet files of a stack. The helper refuses the kinds that
// it does not support. Images come from the registry only: root never builds.
func (s server) units(ctx context.Context, name, version string, spec stack) (map[string]string, error) {
	units := map[string]string{}
	var containers, networks, placeholders int
	for _, file := range slices.Sorted(maps.Keys(spec.files)) {
		if !quadletFile.MatchString(file) {
			continue
		}
		text, err := s.text(ctx, spec, file)
		if err != nil {
			return nil, err
		}
		if spec.Repo != "" {
			if filepath.Ext(file) == ".container" && helper.UsesAppImage(file, text) {
				placeholders++
			}
			text = strings.ReplaceAll(text, "@IMAGE@", "ghcr.io/"+strings.ToLower(spec.Repo)+":"+version)
		}
		switch filepath.Ext(file) {
		case ".container":
			containers++
		case ".network":
			networks++
		}
		if file == "app.container" {
			file = name + ".container"
		}
		if _, twice := units[file]; twice {
			return nil, fmt.Errorf("app.container is another name for %s, keep one of them", file)
		}
		units[file] = text
	}
	if containers == 0 {
		return nil, errors.New("add app.container")
	}
	if spec.Repo != "" && placeholders == 0 {
		return nil, errors.New("a .container file needs @IMAGE@")
	}
	if networks == 0 {
		units[name+".network"] = "[Network]\n"
	}
	return units, nil
}

// checkFiles inspects a push without starting a runtime or running what it proposes.
func (s server) checkFiles(ctx context.Context, stacks map[string]stack) error {
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		if err := s.checkStack(ctx, name, stacks[name]); err != nil {
			return fmt.Errorf("stacks/%s: %w", name, err)
		}
	}
	return s.checkRoutes(ctx, stacks)
}

func (s server) checkStack(ctx context.Context, name string, spec stack) error {
	switch spec.Runtime {
	case "":
		for path := range spec.files {
			if path == "compose.yml" || path == "app" || path == "image" || quadletFile.MatchString(path) {
				return fmt.Errorf("stack.yml has no runtime, so nothing would start %s", path)
			}
		}
		return nil
	case "podman":
		_, err := s.image(ctx, spec)
		return err
	case "native":
		// Only a push checks this. An approved commit with such a name must not
		// block the other stacks.
		if config.HeraldState(name) {
			return fmt.Errorf("a native stack keeps its data in /var/lib/herald-%s, and that directory belongs to Herald, choose another name", name)
		}
		if _, ok := spec.files["app"]; !ok {
			return errors.New("missing native app")
		}
		return nil
	case "quadlet":
		units, err := s.units(ctx, name, "latest", spec)
		if err != nil {
			return err
		}
		return helper.CheckQuadlet(name, units)
	}
	text, err := s.composeFile(ctx, spec)
	if err != nil {
		return err
	}
	return checkCompose(text, spec.files, spec.Repo != "")
}

func (s server) image(ctx context.Context, spec stack) (string, error) {
	raw, err := read(s.git(ctx, "cat-file", "blob", spec.files["image"].object), 321)
	img := strings.TrimSuffix(raw, "\n")
	if err != nil || !helper.ValidImage(img) {
		return "", errors.New("image needs a fully qualified repository@sha256:digest")
	}
	return img, nil
}
