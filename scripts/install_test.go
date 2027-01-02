package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual installer in a temporary tree. Only file creation
// runs for real. No system users, services or host settings change.
func TestInstaller(t *testing.T) {
	src, err := os.ReadFile("../install/setup.sh")
	if err != nil {
		t.Fatal(err)
	}
	units, err := filepath.Abs("../install/units")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, args string
		reject     bool
	}{
		{"sync failure", "", true}, {"local", "", false}, {"local webhook", "--webhook", true}, {"native", "", false}, {"webhook", "--webhook", false}, {"docker", "--with-docker", false}, {"existing", "", true}, {"webhook without credential", "--webhook", true}, {"invalid domain", "", true}, {"old caddy", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, content string) {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0755); err != nil {
					t.Fatal(err)
				}
			}
			read := func(name string) string {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			write("key.pub", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n")
			version := "v2.11.9 h1:hash="
			if tc.name == "old caddy" || tc.name == "local" {
				version = "2.6.2"
			}
			write("usr/bin/caddy", "#!/bin/sh\necho '"+version+"'\n")
			write("etc/tmpfiles.d/placeholder", "")
			write("etc/systemd/system/placeholder", "")
			if tc.name == "webhook" {
				write("etc/credstore.encrypted/herald-webhook", "fixture")
			}
			if tc.name == "existing" {
				write("etc/herald/server", "keep")
			}
			if err := os.Symlink(units, filepath.Join(dir, "units")); err != nil {
				t.Fatal(err)
			}
			script := strings.NewReplacer("systemd-tmpfiles", "fake_tmpfiles", "/etc/", dir+"/etc/", "/home/", dir+"/home/", "/usr/", dir+"/usr/", "/var/", dir+"/var/").Replace(string(src))
			write("setup.sh", `set -eu
sync() {
    if [ "$scenario" = "sync failure" ] && [ -f "$1" ]; then exit 1; fi
    command sync "$@"
}
id() { [ "$1" = caddy ]; }
useradd() { echo "$*" >> grants; }
groupadd() { echo "$*" >> grants; }
usermod() { echo "$*" >> grants; }
systemctl() { echo "$*" >> services; }
fake_tmpfiles() { :; }
runuser() { echo "$*" >> runs; }
docker() { :; }
install() {
    if [ "$1" = -d ]; then
        shift
        while [ "$#" -gt 0 ]; do case "$1" in -*) shift 2 ;; *) mkdir -p "$1"; shift ;; esac; done
    else
        while [ "$#" -gt 2 ]; do shift 2; done
        cp "$1" "$2"
    fi
}
`+script)
			domain := "review.example.com"
			if strings.HasPrefix(tc.name, "local") {
				domain = "--local-approval"
			}
			if tc.name == "invalid domain" {
				domain = "not/a/domain"
			}
			c := exec.CommandContext(t.Context(), "sh", append([]string{"setup.sh", "/bin/true", "lab", domain, "key.pub"}, strings.Fields(tc.args)...)...)
			c.Dir = dir
			c.Env = append(os.Environ(), "scenario="+tc.name)
			out, err := c.CombinedOutput()
			if (err != nil) != tc.reject {
				t.Fatalf("installer: %v %s", err, out)
			}
			if tc.name == "sync failure" {
				if _, err := os.Stat(filepath.Join(dir, "usr/local/bin/herald")); !os.IsNotExist(err) {
					t.Fatal("published unsynced binary")
				}
				return
			}
			if tc.reject {
				if _, err := os.Stat(filepath.Join(dir, "grants")); !os.IsNotExist(err) {
					t.Fatal("modified grants on rejected install")
				}
				return
			}
			if strings.Contains(read("grants"), "-aG docker") != (tc.name == "docker") {
				t.Fatal("unexpected Docker access")
			}
			if strings.Contains(read("services"), "herald.webhook.socket") != (tc.name == "webhook") {
				t.Fatal("unexpected webhook activation")
			}
			if !strings.Contains(read("home/herald/.ssh/authorized_keys"), "restrict,command=\"") {
				t.Fatal("unrestricted SSH key")
			}
			if tc.name == "local" {
				for _, name := range []string{"etc/herald/Caddyfile", "etc/systemd/system/herald.approvals.socket", "etc/systemd/system/herald.webhook.socket", "etc/systemd/system/herald.routes.path", "etc/systemd/system/caddy.service.d/herald.conf"} {
					if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
						t.Fatal("unexpected file", name)
					}
				}
				if !strings.Contains(read("etc/herald/server"), "HERALD_ORIGIN=local") || strings.Contains(read("services")+read("runs")+read("etc/tmpfiles.d/herald.conf"), "caddy") {
					t.Fatal("local install used Caddy")
				}
				return
			}
			if !strings.Contains(read("etc/herald/Caddyfile"), "herald-approvals.sock") || !strings.Contains(read("services"), "herald.drain.path") || !strings.Contains(read("runs"), "herald enroll") {
				t.Fatal("missing approval wiring")
			}
		})
	}
}
