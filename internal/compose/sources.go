package compose

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// CheckSources refuses a compose file from an app repo that makes compose read
// files outside the repo: through include, which brings another stack's .env into
// the variables of the file, or through extends. Use it before `docker compose
// config`, whose output no longer shows either.
func CheckSources(co Checkout) error {
	c, err := newHostCheck(co)
	if err != nil {
		return err
	}
	c.sources(co.ComposeFile)
	c.belowWritable()
	return c.err()
}

// sources checks the compose file and every file it includes or extends.
func (c *hostCheck) sources(composeFile string) {
	if rel, err := filepath.Rel(c.dir, composeFile); err != nil || !filepath.IsLocal(rel) {
		return // config.yml names a file of its own, which the app cannot change
	}
	w := &sourceWalk{c: c, seen: map[string]bool{}}
	w.file(composeFile, filepath.Dir(composeFile))
}

// sourceWalk follows the files of one compose file. Which directory a relative
// path starts from depends on how its file was reached: the project directory or the
// file's own. The walk tries both, and each result must be in the repo.
type sourceWalk struct {
	c    *hostCheck
	seen map[string]bool
}

func (w *sourceWalk) file(path, projectDir string) {
	key := path + "\x00" + projectDir
	if w.seen[key] {
		return
	}
	w.seen[key] = true
	if _, ok := w.c.startPath("compose file", path); !ok {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		w.c.add("compose file %q cannot be read", path)
		return
	}
	defer f.Close()
	bases := []string{projectDir, filepath.Dir(path)}
	for dec := yaml.NewDecoder(f); ; { // compose reads every document of a file
		var doc map[string]any
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			w.c.add("compose file %q: %v", path, err)
			return
		}
		w.includes(doc["include"], bases)
		services, _ := doc["services"].(map[string]any)
		for name, service := range services {
			s, _ := service.(map[string]any)
			if extends, ok := s["extends"].(map[string]any); ok && extends["file"] != nil {
				w.follow("service "+name+": extends file", extends["file"], bases, nil)
			}
		}
	}
}

func (w *sourceWalk) includes(include any, bases []string) {
	if include == nil {
		return
	}
	entries, ok := include.([]any)
	if !ok {
		w.c.add("include is not a list")
		return
	}
	for _, entry := range entries {
		long, ok := entry.(map[string]any)
		if !ok {
			long = map[string]any{"path": entry}
		}
		var projectDirs []string
		for key, value := range long {
			switch key {
			case "path":
			case "env_file":
				w.paths("include env_file", value, bases)
			case "project_directory":
				projectDirs = w.paths("include project_directory", value, bases)
			default:
				w.c.add("include %s is not allowed", key)
			}
		}
		w.follow("include", long["path"], bases, projectDirs)
	}
}

// follow checks the files that value names and what they read in turn.
// projectDirs is empty when they start from their own directory.
func (w *sourceWalk) follow(what string, value any, bases, projectDirs []string) {
	found := false
	for _, path := range w.paths(what, value, bases) {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		found = true
		dirs := projectDirs
		if len(dirs) == 0 {
			dirs = []string{filepath.Dir(path)}
		}
		for _, dir := range dirs {
			// Compose reads it without being told to.
			w.c.startPath("include env_file", filepath.Join(dir, ".env"))
			w.file(path, dir)
		}
	}
	if !found {
		w.c.add("%s %v is not a file in the repo", what, value) // also a remote one
	}
}

// paths resolves one path or a list of them against every base and returns the
// ones in the repo.
func (w *sourceWalk) paths(what string, value any, bases []string) []string {
	list, ok := value.([]any)
	if !ok {
		list = []any{value}
	}
	var out []string
	for _, v := range list {
		p, ok := v.(string)
		if !ok || p == "" || strings.Contains(p, "$") {
			w.c.add("%s %v is not a plain path", what, v) // a variable can hold any path
			continue
		}
		for _, base := range bases {
			abs := p
			if !filepath.IsAbs(p) {
				abs = filepath.Join(base, p)
			}
			if _, ok := w.c.startPath(what, abs); ok && !slices.Contains(out, abs) {
				out = append(out, abs)
			}
		}
	}
	return out
}
