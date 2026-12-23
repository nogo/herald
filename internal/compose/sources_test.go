package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckSources(t *testing.T) {
	const include = "services:\n  inc: {image: x}\n"
	for name, tt := range map[string]struct {
		compose string
		files   map[string]string // further files of the repo; "-> x" is a link
		want    string            // substring of the error; "" means allowed
	}{
		"no include": {"services: {app: {image: x}}\n", nil, ""},
		"include in the repo": {"include: [sub/c.yml, {path: [sub/c.yml], env_file: sub/inc.env}]\n",
			map[string]string{"sub/c.yml": include, "sub/inc.env": "A=1"}, ""},
		"nested include beside its file": {"include: [sub/c.yml]\n",
			map[string]string{"sub/c.yml": "include: [../other/d.yml]\n", "other/d.yml": include}, ""},
		"env_file of another stack": {"include: [{path: sub/c.yml, env_file: ../../budget/.env}]\n",
			map[string]string{"sub/c.yml": include}, "include env_file"},
		"env_file list, absolute": {"include: [{path: sub/c.yml, env_file: [a.env, /opt/deploy/budget/.env]}]\n",
			map[string]string{"sub/c.yml": include}, `"/opt/deploy/budget/.env" is outside`},
		"env_file from a variable": {"include: [{path: sub/c.yml, env_file: '${X:-/opt/deploy/budget/.env}'}]\n",
			map[string]string{"sub/c.yml": include}, "not a plain path"},
		"env_file through a link": {"include: [{path: sub/c.yml, env_file: a.env}]\n",
			map[string]string{"sub/c.yml": include, "a.env": "-> /etc/hostname"}, "outside the repo"},
		"the .env that compose reads by itself": {"include: [sub/c.yml]\n",
			map[string]string{"sub/c.yml": include, "sub/.env": "-> /etc/hostname"}, "include env_file"},
		"project directory outside": {"include: [{path: sub/c.yml, project_directory: ../..}]\n",
			map[string]string{"sub/c.yml": include}, "project_directory"},
		"in a nested include": {"include: [sub/c.yml]\n",
			map[string]string{"sub/c.yml": "include: [{path: d.yml, env_file: /etc/x}]\n", "sub/d.yml": include}, "include env_file"},
		"in an extended file": {"services: {app: {extends: {file: sub/c.yml, service: inc}}}\n",
			map[string]string{"sub/c.yml": "services: {inc: {extends: {file: /opt/x.yml, service: a}}}\n"}, "extends file"},
		"in a second document": {"services: {}\n---\ninclude: [{path: sub/c.yml, env_file: /etc/x}]\n",
			map[string]string{"sub/c.yml": include}, "include env_file"},
		"through an anchor": {"x-i: &i [{path: sub/c.yml, env_file: /etc/x}]\ninclude: *i\n",
			map[string]string{"sub/c.yml": include}, "include env_file"},
		"remote include":    {"include: ['https://github.com/a/b.git']\n", nil, "not a file in the repo"},
		"include of itself": {"include: [compose.yml]\n", nil, ""},
		"key nobody has looked at": {"include: [{path: sub/c.yml, new: 1}]\n",
			map[string]string{"sub/c.yml": include}, "include new is not allowed"},
		"broken YAML": {"include: [\n", nil, "compose.yml"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "app", "repo")
			files := map[string]string{"compose.yml": tt.compose}
			for path, content := range tt.files {
				files[path] = content
			}
			for path, content := range files {
				path = filepath.Join(dir, path)
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				var err error
				if target, link := strings.CutPrefix(content, "-> "); link {
					err = os.Symlink(target, path)
				} else {
					err = os.WriteFile(path, []byte(content), 0644)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			err := CheckSources(Checkout{Dir: dir, ComposeFile: filepath.Join(dir, "compose.yml")})
			if tt.want == "" && err != nil {
				t.Fatalf("want allowed, got %v", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("got %v, want an error containing %q", err, tt.want)
			}
		})
	}
}
