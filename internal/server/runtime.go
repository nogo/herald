package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
)

// apply starts one resolved version. The files come from the approved commit.
// previous is the last version that ran.
func (s server) apply(ctx context.Context, name string, spec stack, version, previous string) error {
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
		return s.quadlet(ctx, helper.QuadletApply{Stack: name, Units: units, Secrets: spec.Secrets})
	}
	definition, err := s.composeFile(ctx, spec)
	if err != nil {
		return err
	}
	if spec.Repo != "" {
		s.say(name, "building the image")
		image, err := s.build(ctx, name, version, spec)
		if err != nil {
			return err
		}
		definition = strings.ReplaceAll(definition, "@IMAGE@", image)
	}
	if err := s.compose(ctx, name, definition, spec.Secrets); err != nil {
		return err
	}
	s.pruneImages(ctx, name, version, previous)
	return nil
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
	c := command(ctx, "docker", "build", "--tag", image, src)
	c.Dir = src
	// The worker's home belongs to root. Buildx needs a place for its state.
	c.Env = append(c.Env, "BUILDX_CONFIG="+filepath.Join(s.dir, "buildx"))
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("docker build failed for %s", version)
	}
	return image, nil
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

func (s server) compose(ctx context.Context, name, definition string, secrets config.Secrets) error {
	dir := filepath.Join(s.dir, "compose", name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, "compose.yml")
	var env []string
	if len(secrets) > 0 {
		client, err := helper.Dial(s.helperSocket)
		if err != nil {
			return err
		}
		vars, err := client.ResolveSecrets(ctx, name, secrets)
		if err != nil {
			return err
		}
		for k, v := range vars {
			env = append(env, k+"="+v)
		}
	}
	check := command(ctx, "docker", "compose", "-p", "herald-"+name, "-f", "-", "config", "--quiet")
	check.Env = append(check.Env, env...)
	check.Dir = dir
	check.Stdin = strings.NewReader(definition)
	if err := check.Run(); err != nil {
		return errors.New("checking approved compose.yml failed")
	}
	if err := save(path, []byte(definition), 0600); err != nil {
		return err
	}
	c := command(ctx, "docker", "compose", "-p", "herald-"+name, "-f", path, "up", "--detach", "--remove-orphans", "--wait", "--wait-timeout", "120")
	c.Env = append(c.Env, env...)
	c.Dir = dir
	if err := c.Run(); err != nil {
		return composeError("compose up failed", name)
	}
	return s.settled(ctx, name)
}

// settled looks again after the start. Compose calls a container without a
// health check ready as soon as it runs, even if it then crashes in a loop.
func (s server) settled(ctx context.Context, name string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(s.settle):
	}
	out, err := read(s.project(ctx, name, "ps", "--all", "--format", "{{.Service}} {{.State}} {{.ExitCode}}"), 1<<20)
	if err != nil {
		return composeError("cannot read the state after the start", name)
	}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != "running" && (f[1] != "exited" || f[2] != "0") {
			return composeError("a service stopped after the start", name)
		}
	}
	return nil
}

// composeError names the command that shows what the app printed. Herald does
// not read that output, because it may hold secrets.
func composeError(cause, name string) error {
	return errors.New(cause + "; " + helper.OutputHint + "sudo docker compose -p herald-" + name + " logs")
}

// project addresses running containers by label. It needs neither the compose
// file nor its secrets, so a stack can always be stopped.
func (s server) project(ctx context.Context, name string, args ...string) *exec.Cmd {
	c := command(ctx, "docker", append([]string{"compose", "-p", "herald-" + name}, args...)...)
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
	return client.ApplyQuadlet(ctx, in)
}

func (s server) podman(ctx context.Context, name, image string) error {
	client, err := helper.Dial(s.helperSocket)
	if err != nil {
		return err
	}
	return client.ApplyImage(ctx, helper.ImageApply{Stack: name, Image: image})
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
	return client.ApplyNative(ctx, helper.NativeApply{Stack: name, Binary: hash, Secrets: spec.Secrets})
}

func (s server) stop(ctx context.Context, name, runtime string) error {
	switch runtime {
	case "": // only a route, and writeRoutes drops it
		return nil
	case "compose":
		if err := s.project(ctx, name, "down").Run(); err != nil {
			return composeError("compose down failed", name)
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

// units renders app.container and its network. Images come from the registry
// only: root never builds.
func (s server) units(ctx context.Context, name, version string, spec stack) (map[string]string, error) {
	text, err := s.text(ctx, spec, "app.container")
	if err != nil {
		return nil, err
	}
	if spec.Repo != "" {
		if !strings.Contains(text, "@IMAGE@") {
			return nil, errors.New("app.container needs @IMAGE@")
		}
		text = strings.ReplaceAll(text, "@IMAGE@", "ghcr.io/"+strings.ToLower(spec.Repo)+":"+version)
	}
	return map[string]string{name + ".container": text, name + ".network": "[Network]\n"}, nil
}

// checkFiles inspects a push without starting a runtime or running what it proposes.
func (s server) checkFiles(ctx context.Context, stacks map[string]stack) error {
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		if err := s.checkStack(ctx, name, stacks[name]); err != nil {
			return fmt.Errorf("stacks/%s: %w", name, err)
		}
	}
	return checkRoutes(stacks)
}

func (s server) checkStack(ctx context.Context, name string, spec stack) error {
	switch spec.Runtime {
	case "":
		for path := range spec.files {
			if path == "compose.yml" || path == "app" || path == "image" || path == "app.container" {
				return fmt.Errorf("stack.yml has no runtime, so nothing would start %s", path)
			}
		}
		return nil
	case "podman":
		_, err := s.image(ctx, spec)
		return err
	case "native":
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
	_, err := s.composeFile(ctx, spec)
	return err
}

func (s server) image(ctx context.Context, spec stack) (string, error) {
	raw, err := read(s.git(ctx, "cat-file", "blob", spec.files["image"].object), 321)
	img := strings.TrimSuffix(raw, "\n")
	if err != nil || !helper.ValidImage(img) {
		return "", errors.New("image needs a fully qualified repository@sha256:digest")
	}
	return img, nil
}
