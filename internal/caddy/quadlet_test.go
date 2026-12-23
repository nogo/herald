package caddy

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
)

type fakeSecrets map[string]string

func (f fakeSecrets) Get(k string) (string, error) {
	v, ok := f[k]
	if !ok {
		return "", fmt.Errorf("no %s", k)
	}
	return v, nil
}

// quadletEnv fakes systemctl and systemd-run on PATH. Both append their argv
// to log, one call per line; systemd-run also appends its stdin to stdinLog.
// `systemctl --user is-active` prints the content of the file named active
// (default "inactive") and exits non-zero unless it is "active".
//
// docker logs too; `docker ps` prints the content of the file named oldCaddy
// (default empty), standing in for a running caddy-docker-proxy container.
type quadletEnv struct {
	log, stdinLog, active, configHome, oldCaddy string
}

func newQuadletEnv(t *testing.T) *quadletEnv {
	t.Helper()
	root := t.TempDir()
	e := &quadletEnv{
		log:        filepath.Join(root, "calls.log"),
		stdinLog:   filepath.Join(root, "stdin.log"),
		active:     filepath.Join(root, "active"),
		configHome: filepath.Join(root, "config"),
		oldCaddy:   filepath.Join(root, "old-caddy"),
	}
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	systemctl := fmt.Sprintf(`#!/bin/sh
echo "systemctl $*" >> %q
case "$*" in
*is-active*)
	state=inactive
	[ -f %q ] && state=$(cat %q)
	echo "$state"
	[ "$state" = active ]
	exit $?
	;;
esac
exit 0
`, e.log, e.active, e.active)
	systemdRun := fmt.Sprintf(`#!/bin/sh
echo "systemd-run $*" >> %q
cat >> %q
exit 0
`, e.log, e.stdinLog)
	docker := fmt.Sprintf(`#!/bin/sh
echo "docker $*" >> %q
case "$1" in
ps) [ -f %q ] && cat %q ;;
esac
exit 0
`, e.log, e.oldCaddy, e.oldCaddy)
	for name, body := range map[string]string{"systemctl": systemctl, "systemd-run": systemdRun, "docker": docker} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", e.configHome)
	return e
}

func (e *quadletEnv) calls(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(e.log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func (e *quadletEnv) unitDir() string {
	return filepath.Join(e.configHome, "containers", "systemd", "herald-caddy")
}

// quadletConfig has no compose stack, so Caddy runs in Quadlet mode.
func quadletConfig(t *testing.T) *config.Config {
	return &config.Config{
		Server: config.Server{
			Name:         "mail",
			ServicesDir:  t.TempDir(),
			AcmeEmail:    "ops@example.com",
			DeployDomain: "herald.example.com",
			Proxy:        config.ProxyQuadlet,
		},
		Routes: map[string]config.Route{
			"nas": {Domain: "nas.example.com", Upstream: "192.168.1.5:5000"},
		},
		Stacks: map[string]config.Stack{
			"wiki":  {Path: "stacks/wiki", Runtime: config.RuntimeQuadlet, Domain: "wiki.example.com", Upstream: "host:8080"},
			"mail":  {Path: "stacks/mail", Runtime: config.RuntimeQuadlet},
			"other": {Path: "stacks/other", Runtime: config.RuntimeQuadlet, Domain: "other.example.com", Upstream: "10.0.0.2:81"},
		},
	}
}

// The proxy runtime is the server's choice, never derived from the stacks:
// adding a compose stack must not move Caddy and its certificates.
func TestUsesDocker(t *testing.T) {
	cfg := quadletConfig(t)
	if (&CaddyManager{Config: cfg}).UsesDocker() {
		t.Error("UsesDocker = true with server.proxy: quadlet")
	}
	cfg.Server.Proxy = ""
	if !(&CaddyManager{Config: cfg}).UsesDocker() {
		t.Error("UsesDocker = false with server.proxy unset; docker is the default")
	}
}

func TestRenderCaddyfile_Sites(t *testing.T) {
	m := &CaddyManager{Config: quadletConfig(t), HeraldPort: 9483}
	got, err := m.renderCaddyfile(false)
	if err != nil {
		t.Fatal(err)
	}
	want := `{
	email ops@example.com
}

herald.example.com {
	reverse_proxy 127.0.0.1:9483
}

nas.example.com {
	reverse_proxy 192.168.1.5:5000
}

other.example.com {
	reverse_proxy 10.0.0.2:81
}

wiki.example.com {
	reverse_proxy 127.0.0.1:8080
}
`
	if got != want {
		t.Errorf("Caddyfile:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderCaddyfile_DNSAndWildcard(t *testing.T) {
	cfg := quadletConfig(t)
	cfg.Server.AcmeCA = "https://acme-staging-v02.api.letsencrypt.org/directory"
	cfg.Server.TLS = &config.TLSConfig{DNS: "hetzner", Wildcard: "*.example.com",
		Resolvers: []string{"1.1.1.1", "9.9.9.9:53"}, PropagationDelay: "30s"}
	m := &CaddyManager{Config: cfg, HeraldPort: 9483}
	got, err := m.renderCaddyfile(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\tacme_ca https://acme-staging-v02.api.letsencrypt.org/directory\n",
		"\tcert_issuer acme {\n\t\tdns hetzner {env.HETZNER_API_TOKEN}\n\t\tresolvers 1.1.1.1 9.9.9.9:53\n\t\tpropagation_delay 30s\n\t}\n",
		"\n*.example.com {\n\trespond 404\n}\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Caddyfile lacks %q:\n%s", want, got)
		}
	}
	// Without DNS-01 the wildcard cannot be issued, so it is left out.
	plain, err := m.renderCaddyfile(false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "*.example.com") || strings.Contains(plain, "cert_issuer") {
		t.Errorf("non-DNS Caddyfile has DNS parts:\n%s", plain)
	}
}

func TestRenderCaddyfile_RejectsBreakout(t *testing.T) {
	cfg := quadletConfig(t)
	cfg.Routes["bad"] = config.Route{Domain: "x.example.com {\n}", Upstream: "1.2.3.4:80"}
	if _, err := (&CaddyManager{Config: cfg}).renderCaddyfile(false); err == nil {
		t.Fatal("renderCaddyfile accepted a domain with a brace and newline")
	}
}

func TestRenderContainerUnit(t *testing.T) {
	cfg := quadletConfig(t)
	m := &CaddyManager{Config: cfg}
	stock := m.renderContainerUnit(false)
	for _, want := range []string{
		"ContainerName=herald-caddy\n",
		"Image=docker.io/library/caddy:2.11.4\n",
		"Network=host\n",
		"Volume=herald-caddy-data:/data\n",
		"Volume=herald-caddy-config:/config\n",
		"Volume=" + filepath.Join(cfg.Server.ServicesDir, "caddy", "Caddyfile") + ":/etc/caddy/Caddyfile:ro,Z\n",
		"[Install]\nWantedBy=default.target\n",
	} {
		if !strings.Contains(stock, want) {
			t.Errorf("unit lacks %q:\n%s", want, stock)
		}
	}
	if strings.Contains(stock, "Secret=") || strings.Contains(stock, "docker.sock") {
		t.Errorf("stock unit has a secret or a socket:\n%s", stock)
	}
	dns := m.renderContainerUnit(true)
	for _, want := range []string{"Image=herald-caddy.build\n", "Secret=herald-caddy.hetzner_token,type=env,target=HETZNER_API_TOKEN\n"} {
		if !strings.Contains(dns, want) {
			t.Errorf("DNS unit lacks %q:\n%s", want, dns)
		}
	}
}

func TestStartQuadlet_WritesUnitsAndRestarts(t *testing.T) {
	e := newQuadletEnv(t)
	cfg := quadletConfig(t)
	m := &CaddyManager{Config: cfg, Logger: slog.Default(), HeraldPort: 9483}

	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	calls := e.calls(t)
	reload := strings.Index(calls, "systemctl --user daemon-reload")
	restart := strings.Index(calls, "systemctl --user restart herald-caddy.service")
	if reload < 0 || restart < reload {
		t.Fatalf("want daemon-reload before restart, got:\n%s", calls)
	}
	if strings.Contains(calls, "docker stop") || strings.Contains(calls, "docker compose") {
		t.Errorf("Quadlet mode stopped or started a Docker caddy that was not running:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(e.unitDir(), "herald-caddy.container")); err != nil {
		t.Errorf("container unit not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.unitDir(), "herald-caddy.build")); err == nil {
		t.Error("build unit written without DNS-01")
	}
	if _, err := os.Stat(filepath.Join(cfg.Server.ServicesDir, "caddy", "Caddyfile")); err != nil {
		t.Errorf("Caddyfile not written: %v", err)
	}
	if m.ComposeStale() {
		t.Error("ComposeStale = true right after Start")
	}
}

func TestStartQuadlet_NothingToDoWhenUnchangedAndActive(t *testing.T) {
	e := newQuadletEnv(t)
	m := &CaddyManager{Config: quadletConfig(t), Logger: slog.Default(), HeraldPort: 9483}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.active, []byte("active"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.log); err != nil {
		t.Fatal(err)
	}

	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := e.calls(t); strings.Contains(calls, "restart") || strings.Contains(calls, "daemon-reload") {
		t.Errorf("second Start changed something:\n%s", calls)
	}

	// A config change makes it stale and restarts Caddy.
	m.Config.Routes["new"] = config.Route{Domain: "new.example.com", Upstream: "10.0.0.9:80"}
	if !m.ComposeStale() {
		t.Fatal("ComposeStale = false after adding a route")
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := e.calls(t); !strings.Contains(calls, "restart herald-caddy.service") {
		t.Errorf("Start after a route change did not restart:\n%s", calls)
	}
}

func TestStartQuadlet_TokenOnlyOnStdin(t *testing.T) {
	e := newQuadletEnv(t)
	const token = "hetzner-token-value-xyz"
	cfg := quadletConfig(t)
	cfg.Server.TLS = &config.TLSConfig{DNS: "hetzner"}
	m := &CaddyManager{Config: cfg, Logger: slog.Default(), HeraldPort: 9483,
		Secrets: fakeSecrets{HetznerTokenKey: token}}

	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := e.calls(t)
	if strings.Contains(calls, token) {
		t.Errorf("token appears in argv:\n%s", calls)
	}
	if !strings.Contains(calls, "systemd-run --user --wait --pipe --quiet podman secret create --replace herald-caddy.hetzner_token -") {
		t.Errorf("no podman secret create:\n%s", calls)
	}
	stdin, err := os.ReadFile(e.stdinLog)
	if err != nil || !strings.Contains(string(stdin), token) {
		t.Errorf("token not on stdin: %q, %v", stdin, err)
	}
	// The DNS image is rebuilt before the container restarts.
	build := strings.Index(calls, "restart herald-caddy-build.service")
	restart := strings.Index(calls, "restart herald-caddy.service")
	if build < 0 || restart < build {
		t.Errorf("want build restart before caddy restart:\n%s", calls)
	}
	// No file holds the token.
	for _, dir := range []string{cfg.Server.ServicesDir, e.configHome} {
		filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if data, _ := os.ReadFile(p); strings.Contains(string(data), token) {
					t.Errorf("%s contains the token", p)
				}
			}
			return nil
		})
	}
	if _, err := os.Stat(filepath.Join(e.unitDir(), "herald-caddy.build")); err != nil {
		t.Errorf("build unit not written: %v", err)
	}
}

func TestStopAndIsRunningQuadlet(t *testing.T) {
	e := newQuadletEnv(t)
	m := &CaddyManager{Config: quadletConfig(t), Logger: slog.Default()}
	running, err := m.IsRunning(context.Background())
	if err != nil || running {
		t.Fatalf("IsRunning = %v, %v; want false, nil", running, err)
	}
	if err := os.WriteFile(e.active, []byte("active"), 0644); err != nil {
		t.Fatal(err)
	}
	if running, err := m.IsRunning(context.Background()); err != nil || !running {
		t.Fatalf("IsRunning = %v, %v; want true, nil", running, err)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := e.calls(t); !strings.Contains(calls, "systemctl --user stop herald-caddy.service") {
		t.Errorf("Stop did not stop the service:\n%s", calls)
	}
}

func TestContainerCmd_PicksPodmanWhenQuadletInstalled(t *testing.T) {
	e := newQuadletEnv(t)
	if got := containerCmd(context.Background(), "logs", "herald-caddy").Args[0]; got != "docker" {
		t.Errorf("without a Quadlet unit: %s, want docker", got)
	}
	if err := os.MkdirAll(e.unitDir(), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.unitDir(), "herald-caddy.container"), []byte("[Container]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	args := containerCmd(context.Background(), "logs", "herald-caddy").Args
	if strings.Join(args, " ") != "systemd-run --user --wait --pipe --quiet podman logs herald-caddy" {
		t.Errorf("with a Quadlet unit: %q", args)
	}
}

func TestMissingPath(t *testing.T) {
	for _, msg := range []string{
		`Error: Could not find the file /data/caddy/acme in container herald-caddy`,
		`Error: No such container:path: herald-caddy:/data/caddy/acme`,
		`Error: "/data/caddy/acme" could not be found on container herald-caddy: no such file or directory`,
	} {
		if !missingPath(msg) {
			t.Errorf("missingPath(%q) = false", msg)
		}
	}
	if missingPath("permission denied") {
		t.Error("missingPath(permission denied) = true")
	}
}

// A caddy-docker-proxy container left from before server.proxy: quadlet holds
// ports 80/443. Start stops it, with its restart policy off so a reboot cannot
// bring it back, and keeps container and volumes for a switch back.
func TestStartQuadlet_RetiresDockerCaddy(t *testing.T) {
	e := newQuadletEnv(t)
	if err := os.WriteFile(e.oldCaddy, []byte("abc123\n"), 0644); err != nil {
		t.Fatal(err)
	}
	m := &CaddyManager{Config: quadletConfig(t), Logger: slog.Default(), HeraldPort: 9483}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	calls := e.calls(t)
	update := strings.Index(calls, "docker update --restart=no herald-caddy")
	stop := strings.Index(calls, "docker stop herald-caddy")
	restart := strings.Index(calls, "systemctl --user restart herald-caddy.service")
	if update < 0 || stop < update || restart < stop {
		t.Fatalf("want docker update, docker stop, then the Quadlet restart, got:\n%s", calls)
	}
	if strings.Contains(calls, "docker rm") || strings.Contains(calls, "volume") {
		t.Errorf("removed the Docker caddy or its volumes:\n%s", calls)
	}
}

func TestStartQuadlet_FailureIsTriedAgain(t *testing.T) {
	e := newQuadletEnv(t)
	m := &CaddyManager{Config: quadletConfig(t), Logger: slog.New(slog.DiscardHandler)}
	if err := os.WriteFile(e.active, []byte("active"), 0644); err != nil {
		t.Fatal(err)
	}
	// The restart fails, and the old Caddy still runs.
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *restart*) exit 1 ;; *is-active*) echo active ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
	if err := m.Start(t.Context()); err == nil || !m.ComposeStale() {
		t.Fatalf("Start = %v, stale = %v; want an error that the next sync repeats", err, m.ComposeStale())
	}
	t.Setenv("PATH", path)
	if err := m.Start(t.Context()); err != nil || m.ComposeStale() {
		t.Fatalf("Start = %v, stale = %v", err, m.ComposeStale())
	}
	if !strings.Contains(e.calls(t), "restart herald-caddy") {
		t.Errorf("no restart:\n%s", e.calls(t))
	}
}
