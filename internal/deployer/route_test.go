package deployer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
)

func TestCheckPathRoute(t *testing.T) {
	repo := t.TempDir()
	write := func(dir, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, dir, "compose.yml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("wiki", "services:\n  wiki:\n    expose: [\"80\"]\n")
	write("shop", "services:\n  web:\n    expose: [\"3000\"]\n  db:\n    image: postgres\n")
	write("ha", "services:\n  homeassistant:\n    network_mode: host\n")

	for name, tc := range map[string]struct {
		stack config.Stack
		want  string // in the error; empty when it routes
	}{
		"only service":     {config.Stack{Path: "wiki"}, ""},
		"named service":    {config.Stack{Path: "shop", Service: "web"}, ""},
		"upstream":         {config.Stack{Path: "ha", Upstream: "host:8123"}, ""},
		"several services": {config.Stack{Path: "shop"}, "set `service:`"},
		"no port":          {config.Stack{Path: "ha"}, "set `port:`"},
		"no directory":     {config.Stack{Path: "missing"}, "no compose file"},
	} {
		err := checkPathRoute(tc.stack, filepath.Join(repo, tc.stack.Path))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
