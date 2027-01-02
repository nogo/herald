package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/nogo/herald/internal/atomicfile"
)

// unpack writes the stack's directory from the approved commit to a place where
// Docker can mount it and build from it. Each version gets a directory of its
// own, so a container that runs on keeps the files it started with.
func (s server) unpack(ctx context.Context, name string, spec stack) (string, bool, error) {
	parent := filepath.Join(s.dir, "compose", name)
	dir := filepath.Join(parent, spec.tree)
	if _, err := os.Stat(dir); err == nil {
		return dir, false, nil
	}
	if err := atomicfile.MkdirAll(parent, 0700); err != nil {
		return "", false, err
	}
	next, err := os.MkdirTemp(parent, ".next-")
	if err != nil {
		return "", false, err
	}
	defer os.RemoveAll(next)
	for _, name := range slices.Sorted(maps.Keys(spec.files)) {
		if err := s.unpackFile(ctx, filepath.Join(next, name), spec.files[name]); err != nil {
			return "", false, fmt.Errorf("unpacking %s: %w", name, err)
		}
	}
	// A container may run as any user, and the worker's umask hides new files.
	var dirs []string
	err = filepath.WalkDir(next, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
			err = os.Chmod(path, 0755)
		}
		return err
	})
	if err != nil {
		return "", false, err
	}
	// Persist child entries before the tree becomes available to Compose.
	for _, subdir := range slices.Backward(dirs) {
		if err := atomicfile.SyncDir(subdir); err != nil {
			return "", false, err
		}
	}
	if err := os.Rename(next, dir); err != nil {
		return "", false, err
	}
	return dir, true, atomicfile.SyncDir(parent)
}

func (s server) unpackFile(ctx context.Context, path string, f file) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	blob := s.git(ctx, "cat-file", "blob", f.object)
	blob.Stdout = out
	if err := blob.Run(); err != nil {
		return err
	}
	mode := os.FileMode(0644)
	if f.executable {
		mode = 0755
	}
	// A container that starts after a power cut must not mount an empty file.
	return errors.Join(out.Chmod(mode), out.Sync(), out.Close())
}

// pruneFiles removes the versions that no container uses any more. Best effort:
// a leftover must not fail a running deployment.
func (s server) pruneFiles(name, keep string) {
	parent := filepath.Join(s.dir, "compose", name)
	entries, _ := os.ReadDir(parent)
	for _, e := range entries {
		if e.Name() != keep {
			_ = os.RemoveAll(filepath.Join(parent, e.Name()))
		}
	}
}

// checkMount refuses to mount a path of the stack directory that Docker would
// have to create, or that a container could write to. The next version of the
// stack gets a new directory, and the app's data would stay behind.
func checkMount(source string, readOnly bool, files map[string]file) error {
	committed := source == "."
	for name := range files {
		committed = committed || name == source || strings.HasPrefix(name, source+"/")
	}
	switch {
	case !committed:
		return fmt.Errorf("compose.yml mounts ./%s, which is not in the commit. Keep data in a volume or below /srv", source)
	case !readOnly:
		return fmt.Errorf("mount ./%s read-only with :ro, the next version replaces it. Keep data in a volume or below /srv", source)
	}
	return nil
}

// checkModel checks the image and mounts after Compose resolves
// variables and includes. It returns the services that use the release image.
func (s server) checkModel(model, dir, image string, files map[string]file) (map[string]bool, error) {
	var project struct {
		Services map[string]struct {
			Image   string
			Volumes []struct {
				Type, Source string
				ReadOnly     bool `json:"read_only"`
			}
		}
		Volumes map[string]struct {
			Options map[string]string `json:"driver_opts"`
		}
	}
	if err := json.Unmarshal([]byte(model), &project); err != nil {
		return nil, fmt.Errorf("reading the answer of docker compose config: %w", err)
	}
	check := func(source string, readOnly bool) error {
		// Absolute paths elsewhere are the operator's own choice.
		if inside, err := filepath.Rel(s.dir, source); err != nil || !filepath.IsLocal(inside) {
			return nil
		}
		relative, err := filepath.Rel(dir, source)
		if err != nil {
			return err
		}
		return checkMount(relative, readOnly, files)
	}
	release := make(map[string]bool)
	for _, name := range slices.Sorted(maps.Keys(project.Services)) {
		if image != "" && project.Services[name].Image == image {
			release[name] = true
		}
		for _, v := range project.Services[name].Volumes {
			if v.Type == "bind" {
				if err := check(v.Source, v.ReadOnly); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, v := range project.Volumes {
		if device := v.Options["device"]; filepath.IsAbs(device) {
			if err := check(device, false); err != nil {
				return nil, err
			}
		}
	}
	if image != "" && len(release) == 0 {
		return nil, errors.New("no active Compose service uses @IMAGE@, check the service profiles")
	}
	return release, nil
}

// checkCompose checks the image and mounts visible in the proposed file.
// checkModel sees the active services before the deploy.
func checkCompose(text string, files map[string]file, fromRepo bool) error {
	var project struct {
		Services map[string]struct {
			Image   string
			Volumes []yaml.Node
		}
	}
	if err := yaml.Unmarshal([]byte(text), &project); err != nil {
		return fmt.Errorf("compose.yml: %w", err)
	}
	usesImage := false
	for _, name := range slices.Sorted(maps.Keys(project.Services)) {
		usesImage = usesImage || project.Services[name].Image == "@IMAGE@"
		for _, n := range project.Services[name].Volumes {
			var long struct {
				Type, Source string
				ReadOnly     bool `yaml:"read_only"`
			}
			if n.Kind == yaml.ScalarNode {
				source, rest, _ := strings.Cut(n.Value, ":")
				_, options, _ := strings.Cut(rest, ":")
				long.Source, long.ReadOnly = source, slices.Contains(strings.Split(options, ","), "ro")
			} else if n.Decode(&long) != nil || long.Type != "bind" {
				continue
			}
			if !strings.HasPrefix(long.Source, ".") {
				continue // a named volume or a path of the host
			}
			if err := checkMount(path.Clean(long.Source), long.ReadOnly, files); err != nil {
				return err
			}
		}
	}
	if fromRepo && !usesImage {
		return errors.New("compose.yml needs @IMAGE@ as the image of a service")
	}
	return nil
}
