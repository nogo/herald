package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The command of the unit runs here with a fake Caddy, which writes the routes
// during a reload as a second deploy does.
func TestRoutesService_LoadsWhatChangedDuringAReload(t *testing.T) {
	unit, err := os.ReadFile("../install/units/herald.routes.service")
	if err != nil {
		t.Fatal(err)
	}
	_, script, found := strings.Cut(string(unit), "ExecStart=/bin/sh -c '")
	script, _, closed := strings.Cut(script, "' sh /var/lib/herald-routes/sites.caddy\n")
	if !found || !closed {
		t.Fatal("the unit has another command")
	}
	script = strings.ReplaceAll(script, "$$", "$") // as systemd does
	for name, tc := range map[string]struct {
		during string // what happens in reload number $n
		want   string // what each reload read
		fails  bool
	}{
		"no change":             {"", "a ", false},
		"change during the 1st": {"[ $n = 1 ] && echo b >$routes", "a b ", false},
		"change during two":     {"[ $n = 1 ] && echo b >$routes; [ $n = 2 ] && echo c >$routes", "a b c ", false},
		"Caddy refuses":         {"exit 1", "a ", true},
		"refused, then fixed":   {"[ $n = 1 ] && { echo b >$routes; exit 1; }", "a b ", false},
		"fixed, then refused":   {"[ $n = 1 ] && echo b >$routes; [ $n = 2 ] && exit 1", "a b ", true},
		"routes are missing":    {"rm -f $routes; exit 1", "a ", true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			routes, read, caddy := filepath.Join(dir, "sites.caddy"), filepath.Join(dir, "read"), filepath.Join(dir, "caddy")
			fake := "#!/bin/sh\nroutes=" + routes + "\ncat $routes | tr '\\n' ' ' >>" + read + "\nn=$(wc -w <" + read + ")\n" + tc.during + "\nexit 0\n"
			for path, text := range map[string]string{routes: "a\n", caddy: fake} {
				if err := os.WriteFile(path, []byte(text), 0755); err != nil {
					t.Fatal(err)
				}
			}
			out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", strings.ReplaceAll(script, "/usr/bin/caddy", caddy), "sh", routes).CombinedOutput()
			if (err != nil) != tc.fails {
				t.Errorf("result %v, want a failure %t: %s", err, tc.fails, out)
			}
			if got, _ := os.ReadFile(read); string(got) != tc.want {
				t.Errorf("Caddy read %q, want %q", got, tc.want)
			}
		})
	}
}
