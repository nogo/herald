package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual shell prompts, unit rendering and key gate. Redirect
// host paths into a temporary tree and replace privileged tools and downloads.
func TestInstaller(t *testing.T) {
	src, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, args, answers, want string
		reject                    bool
	}{
		{"cancel", "", "3\nn\nn\nn\n", "Cancelled", true},
		{"local", "--yes", "", "Local control socket only", false},
		{"github", "--yes --mode github --with-docker", "", "Docker group: yes", false},
		{"ssh", "", "1\nn\nn\nkey.pub\ny\n", "One SSH key authorized", false},
		{"invalid", "--yes --mode ssh --ssh-key invalid.pub", "", "Expected one plain", true},
		{"update", "--yes", "", "Preserve SSH keys", false},
		{"quadlet proxy", "--yes", "", "server.proxy is quadlet", false},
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
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			write("answers", tc.answers)
			write("key.pub", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n")
			write("invalid.pub", read("key.pub")+read("key.pub"))
			write("etc/systemd/system/herald.service", "ExecStart=/usr/local/bin/herald serve --no-http\n")
			write("etc/subuid", "herald:100000:65536\n")
			write("etc/subgid", read("etc/subuid"))
			write("usr/local/bin/placeholder", "")
			if tc.name == "quadlet proxy" {
				write("etc/herald/repo/config.yml", "server:\n  name: pi\n  proxy: quadlet # rootless\n")
			}
			write("etc/sysctl.d/keep", "")
			if tc.name == "update" {
				write("usr/local/bin/herald", "#!/bin/sh\necho old")
				write("home/herald/.ssh/authorized_keys", "existing")
				write("etc/herald/environment", "")
			}
			script := string(src)
			// Use a file for the input terminal and discard prompts on its output side.
			script = strings.ReplaceAll(script, "/dev/tty", "answers")
			script = strings.ReplaceAll(script, "3<>", "3<")
			script = strings.ReplaceAll(script, ">&3", ">&2")
			script = strings.ReplaceAll(script, "[ -S \"$HELPER_SOCKET\" ]", "true")
			script = strings.NewReplacer("/etc/", dir+"/etc/", "/home/", dir+"/home/", "/opt/", dir+"/opt/", "/usr/local/", dir+"/usr/local/", "/var/lib/", dir+"/var/lib/").Replace(script)
			script = script[:strings.Index(script, "# --- download ---")] + `
BINARY=./mock-herald
NEW_VERSION=test
` + script[strings.Index(script, "if [ -n \"$HTTP_FLAG\" ]; then\n    \"$BINARY\""):]
			write("mock-herald", "#!/bin/sh\necho --no-http")
			write("setup", `set -eu
id() { case "$1" in -u) echo 0 ;; -nG) echo herald ;; *) [ -x usr/local/bin/herald ] ;; esac; }
install() {
 case "$1" in
 -d) for path do :; done; mkdir -p "$path" ;;
 -m) cp "$3" "$4" ;;
 esac
}
useradd() { echo "$*" >> grants; }
usermod() { echo "$*" >> grants; }
chown() { :; }
getent() { :; }
systemctl() { :; }
sysctl() { echo 1024; }
loginctl() { :; }
runuser() { :; }
sshd() { :; }
docker() { :; }
podman() { :; }
git() { :; }
`+script)
			cmd := exec.CommandContext(t.Context(), "sh", append([]string{"setup"}, strings.Fields(tc.args)...)...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.reject || !strings.Contains(string(out), tc.want) {
				t.Fatalf("%v: %s", err, out)
			}
			if tc.reject {
				if _, err := os.Stat(filepath.Join(dir, "grants")); !os.IsNotExist(err) {
					t.Fatal("modified user before confirmation")
				}
				return
			}
			_, err = os.Stat(filepath.Join(dir, "etc/sysctl.d/50-herald.conf"))
			if lowered := err == nil; lowered != (tc.name == "quadlet proxy") {
				t.Fatalf("port limit lowered: %v", lowered)
			}
			unit := read("etc/systemd/system/herald.service")
			docker := tc.name == "github"
			if strings.Contains(unit, "docker.sock") != docker || strings.Contains(unit, "--no-http") == docker {
				t.Fatal(unit)
			}
			keys := "home/herald/.ssh/authorized_keys"
			if tc.name == "update" {
				if read(keys) != "existing" {
					t.Fatal("replaced existing keys")
				}
				return
			}
			if strings.Contains(read("grants"), "-aG docker") != docker {
				t.Fatal("incorrect Docker grant")
			}
			if tc.name != "ssh" {
				if _, err := os.Stat(filepath.Join(dir, keys)); !os.IsNotExist(err) {
					t.Fatal("granted SSH access")
				}
				return
			}
			if !strings.HasPrefix(read(keys), "restrict,command=") {
				t.Fatal("missing key restrictions")
			}
			for _, tool := range []string{"git-upload-pack", "git-receive-pack"} {
				write(tool, "#!/bin/sh\necho \"$1\"")
				for _, repo := range []string{"/etc/herald/server.git", "/etc/other.git"} {
					gate := exec.CommandContext(t.Context(), filepath.Join(dir, "usr/local/lib/herald/git-access"))
					gate.Env = []string{"PATH=" + dir, "SSH_ORIGINAL_COMMAND=" + tool + " '" + dir + repo + "'"}
					got, err := gate.Output()
					if repo == "/etc/herald/server.git" {
						if err != nil || strings.TrimSpace(string(got)) != dir+repo {
							t.Fatalf("gate: %s, %v", got, err)
						}
					} else if err == nil {
						t.Fatal("allowed another repository")
					}
				}
			}
		})
	}
}
