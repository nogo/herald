package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckHostAccess(t *testing.T) {
	repo := t.TempDir()
	// A committed symlink that points out of the repo.
	if err := os.Symlink("/", filepath.Join(repo, "escape")); err != nil {
		t.Fatal(err)
	}
	// $REPO stands for the repo dir, as compose prints absolute paths.
	cases := []struct {
		name  string
		model string
		want  string // substring of the error; "" means allowed
	}{
		{"plain service", `{"services":{"app":{"image":"x"}}}`, ""},
		{"repo contents", `{"services":{"app":{
			"volumes":[{"type":"bind","source":"$REPO"},{"type":"bind","source":"$REPO/data/new"},
				{"type":"volume","source":"db"},{"type":"tmpfs"}],
			"env_file":[{"path":"$REPO/.env.app"}],
			"build":{"context":"$REPO","dockerfile":"Dockerfile","additional_contexts":{"img":"docker-image://alpine"}},
			"network_mode":"service:db","ipc":"private"}},
			"volumes":{"db":{}},
			"secrets":{"s":{"file":"$REPO/secret.txt"}}}`, ""},
		{"git build context", `{"services":{"app":{"build":{"context":"https://github.com/a/b.git"}}}}`, ""},
		{"privileged", `{"services":{"app":{"privileged":true}}}`, "service app: privileged"},
		{"cap_add", `{"services":{"app":{"cap_add":["SYS_ADMIN"]}}}`, "cap_add [SYS_ADMIN]"},
		{"devices", `{"services":{"app":{"devices":[{"source":"/dev/sda"}]}}}`, "devices"},
		{"security_opt", `{"services":{"app":{"security_opt":["apparmor=unconfined"]}}}`, "security_opt"},
		{"no-new-privileges", `{"services":{"app":{"security_opt":["no-new-privileges:true","no-new-privileges"]}}}`, ""},
		{"no-new-privileges beside a loosening option", `{"services":{"app":{"security_opt":["no-new-privileges:true","seccomp=unconfined"]}}}`, `security_opt "seccomp=unconfined"`},
		{"docker api socket", `{"services":{"app":{"use_api_socket":true}}}`, "use_api_socket"},
		{"volumes_from sibling", `{"services":{"app":{"volumes_from":["db:ro"]},"db":{}}}`, ""},
		{"volumes_from container beside a service named container", `{"services":{"app":{"volumes_from":["container:herald-caddy"]},"container":{}}}`, "volumes_from"},
		{"volumes_from container", `{"services":{"app":{"volumes_from":["container:herald-budget-budget-1"]}}}`, "volumes_from"},
		{"privileged post_start", `{"services":{"app":{"post_start":[{"command":["id"],"privileged":true}]}}}`, "post_start hook is privileged"},
		{"privileged pre_stop", `{"services":{"app":{"pre_stop":[{"command":["id"],"privileged":true}]}}}`, "pre_stop hook is privileged"},
		{"published port", `{"services":{"app":{"ports":[{"target":3000,"published":"3000"}]}}}`, "port 3000 published on all interfaces"},
		{"published on 0.0.0.0", `{"services":{"app":{"ports":[{"host_ip":"0.0.0.0","target":70,"published":"7000"}]}}}`, "port 70"},
		{"published on ::", `{"services":{"app":{"ports":[{"host_ip":"::","target":60,"published":"6000"}]}}}`, "port 60"},
		{"random host port", `{"services":{"app":{"ports":[{"target":5000}]}}}`, "port 5000"},
		{"loopback ports", `{"services":{"app":{"ports":[{"host_ip":"127.0.0.1","target":80,"published":"8080"},{"host_ip":"::1","target":90,"published":"9090"}]}}}`, ""},
		{"plain hook", `{"services":{"app":{"post_start":[{"command":["id"]}]}}}`, ""},
		{"own volume and network", `{"name":"herald-x","services":{},
			"volumes":{"data":{"name":"herald-x_data"}},"networks":{"default":{"name":"herald-x_default"}}}`, ""},
		{"another stack's volume", `{"name":"herald-x","volumes":{"data":{"name":"herald-budget_budget-data"}}}`, `volume data is named "herald-budget_budget-data"`},
		{"external volume", `{"name":"herald-x","volumes":{"data":{"name":"data","external":true}}}`, "volume data is external"},
		{"another stack's network", `{"name":"herald-x","networks":{"n":{"name":"herald-bifrost-internal","external":true}}}`, "network n is external"},
		{"renamed network", `{"name":"herald-x","networks":{"n":{"name":"caddy"}}}`, `network n is named "caddy"`},
		{"relative dockerfile outside", `{"services":{"app":{"build":{"context":"$REPO","dockerfile":"../../../etc/herald/x"}}}}`, "dockerfile"},
		{"build host network", `{"services":{"app":{"build":{"context":"$REPO","network":"host"}}}}`, `build network "host"`},
		{"build ssh", `{"services":{"app":{"build":{"context":"$REPO","ssh":["default"]}}}}`, "build ssh"},
		{"build entitlements", `{"services":{"app":{"build":{"context":"$REPO","entitlements":["security.insecure"]}}}}`, "build entitlements"},
		{"build privileged", `{"services":{"app":{"build":{"context":"$REPO","privileged":true}}}}`, "build privileged"},
		{"host network", `{"services":{"app":{"network_mode":"host"}}}`, `network_mode "host"`},
		{"other container network", `{"services":{"app":{"network_mode":"container:herald-prod-app-1"}}}`, "network_mode"},
		{"host pid", `{"services":{"app":{"pid":"host"}}}`, `pid "host"`},
		{"host ipc", `{"services":{"app":{"ipc":"host"}}}`, `ipc "host"`},
		{"host userns", `{"services":{"app":{"userns_mode":"host"}}}`, "userns_mode"},
		{"root bind mount", `{"services":{"app":{"volumes":[{"type":"bind","source":"/"}]}}}`, `bind mount "/" is outside`},
		{"docker socket", `{"services":{"app":{"volumes":[{"type":"bind","source":"/var/run/docker.sock"}]}}}`, "outside the repo"},
		{"parent dir bind", `{"services":{"app":{"volumes":[{"type":"bind","source":"$REPO/../other"}]}}}`, "outside the repo"},
		{"bind through symlink", `{"services":{"app":{"volumes":[{"type":"bind","source":"$REPO/escape/etc"}]}}}`, "outside the repo"},
		{"npipe volume", `{"services":{"app":{"volumes":[{"type":"npipe","source":"x"}]}}}`, `volume type "npipe"`},
		{"another stack's env_file", `{"services":{"app":{"env_file":[{"path":"$REPO/../../prod/.env"}]}}}`, "env_file"},
		{"build context outside", `{"services":{"app":{"build":{"context":"/etc"}}}}`, "build context"},
		{"dockerfile outside", `{"services":{"app":{"build":{"context":"$REPO","dockerfile":"/etc/herald/x"}}}}`, "dockerfile"},
		{"additional context outside", `{"services":{"app":{"build":{"context":"$REPO","additional_contexts":{"h":"/"}}}}}`, "additional_context"},
		{"volume device", `{"volumes":{"v":{"driver_opts":{"type":"none","o":"bind","device":"/"}}}}`, "volume v device"},
		{"secret file outside", `{"secrets":{"s":{"file":"/etc/herald/age.key"}}}`, "secret s file"},
		{"config file outside", `{"configs":{"c":{"file":"/etc/passwd"}}}`, "config c file"},
		{"secret from herald env", `{"secrets":{"s":{"environment":"GITHUB_TOKEN"}}}`, "reads environment variable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := strings.ReplaceAll(tc.model, "$REPO", repo)
			err := CheckHostAccess([]byte(model), repo)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("want allowed, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

// A compose file with several problems reports all of them, so the operator
// fixes them in one round instead of one per failed deploy.
func TestCheckHostAccess_ReportsEveryProblem(t *testing.T) {
	model := `{"services":{"app":{"privileged":true,"pid":"host","volumes":[{"type":"bind","source":"/"}]}}}`
	err := CheckHostAccess([]byte(model), t.TempDir())
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"privileged", "pid", "bind mount"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}
