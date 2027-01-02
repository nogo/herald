package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Use real staging, renames, file locks and rollback. Only the service
// manager and the checks requiring server accounts are simulated.
func TestUpgrade(t *testing.T) {
	script, err := os.ReadFile("../install/upgrade.sh")
	if err != nil {
		t.Fatal(err)
	}
	units, err := filepath.Abs("../install/units")
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"success", "sync failure", "rollback", "rollback sync failure", "missing", "busy", "symlink", "age store", "old caddy"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			put := func(path, value string) {
				t.Helper()
				path = filepath.Join(dir, path)
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(value), 0755); err != nil {
					t.Fatal(err)
				}
			}
			read := func(path string) string {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(dir, path))
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			if err := os.Symlink(units, filepath.Join(dir, "units")); err != nil {
				t.Fatal(err)
			}
			const binary = "usr/local/bin/herald"
			const socket = "etc/systemd/system/herald.approvals.socket"
			put(binary, "old")
			put("new", "new")
			put(socket, "old socket")
			put("etc/herald/server", "original")
			if scenario != "missing" {
				put("etc/herald/Caddyfile", "original")
			}
			version := "v2.11.9 h1:hash="
			if scenario == "old caddy" {
				version = "2.6.2"
			}
			put("usr/bin/caddy", "#!/bin/sh\necho '"+version+"'\n")
			put("etc/systemd/system/caddy.service.d/herald.conf", "override")
			put("etc/tmpfiles.d/herald.conf", "original tmpfiles")
			put("var/lib/herald/state", "original")
			put("var/lib/herald-server/server.git/HEAD", "original")
			put("var/lib/herald-server/lock", "")
			if scenario == "age store" {
				put("var/lib/herald/secrets.age", "original")
			}
			if scenario == "symlink" {
				if err := os.Symlink(filepath.Join(dir, "etc/herald/server"), filepath.Join(dir, "etc/systemd/system/herald.drain.service")); err != nil {
					t.Fatal(err)
				}
			}
			src := strings.NewReplacer("/usr/", dir+"/usr/", "/etc/", dir+"/etc/", "/var/", dir+"/var/", "systemd-analyze", "verify_units", "systemd-tmpfiles", "tmpfiles_create").Replace(string(script))
			put("upgrade.sh", `runuser() { :; }
sync() {
    if [ "$scenario" = "sync failure" ] && [ -f "$1" ]; then return 1; fi
    if [ "$scenario" = "rollback sync failure" ] && [ -e failed ]; then return 1; fi
    command sync "$@"
}
verify_units() { :; }
tmpfiles_create() { :; }
systemctl() {
    echo "$*" >> calls
    case "$*" in
        "is-active --quiet herald.webhook.socket") return 3 ;;
        restart*) case "$scenario" in rollback*) if [ ! -e failed ]; then touch failed; return 1; fi ;; esac ;;
    esac
    return 0
}
`+src)
			args := []string{"sh", "upgrade.sh", "new"}
			if scenario == "busy" {
				args = append([]string{"flock", "var/lib/herald-server/lock"}, args...)
			}
			c := exec.CommandContext(t.Context(), args[0], args[1:]...)
			c.Dir = dir
			c.Env = append(os.Environ(), "scenario="+scenario)
			out, err := c.CombinedOutput()
			if (err == nil) != (scenario == "success") {
				t.Fatalf("upgrade: %v %s", err, out)
			}
			for _, path := range []string{"etc/herald/server", "var/lib/herald/state", "var/lib/herald-server/server.git/HEAD"} {
				if read(path) != "original" {
					t.Fatalf("modified %s", path)
				}
			}
			if scenario == "success" {
				if read(binary) != "new" || read(socket) != read("units/herald.approvals.socket") {
					t.Fatal("release files differ")
				}
				for line := range strings.SplitSeq(read("calls"), "\n") {
					if strings.HasPrefix(line, "restart ") && strings.Contains(line, "herald.webhook.socket") {
						t.Fatal("enabled optional webhook")
					}
				}
				return
			}
			if read(binary) != "old" || read(socket) != "old socket" || read("etc/tmpfiles.d/herald.conf") != "original tmpfiles" {
				t.Fatal("previous files lost")
			}
			if strings.HasPrefix(scenario, "rollback") && strings.Count(read("calls"), "restart ") != 2 {
				t.Fatal("did not reactivate previous services")
			}
			if _, err := os.Stat(filepath.Join(dir, "etc/systemd/system/herald-helper.service")); !os.IsNotExist(err) {
				t.Fatal("new unit left behind")
			}
		})
	}
}
