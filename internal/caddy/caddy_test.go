package caddy

import (
	"bytes"
	"context"
	"fmt"
	"github.com/nogo/herald/internal/config"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
	"time"
)

func TestGenerateComposeContent(t *testing.T) {
	content := generateComposeContent("admin@example.com", "", "deploy.example.com", 8080, nil, nil, nil)

	checks := []string{
		"lucaslorentz/caddy-docker-proxy:2.9",
		"herald-caddy",
		`caddy.email: "admin@example.com"`,
		`caddy_0: "deploy.example.com"`,
		"external: true",
		"caddy_data:",
		"caddy_config:",
		"CADDY_INGRESS_NETWORKS=caddy",
		"/var/run/docker.sock:/var/run/docker.sock:ro",
	}
	for _, want := range checks {
		if !strings.Contains(content, want) {
			t.Errorf("compose content missing %q", want)
		}
	}

	// Must contain the gateway IP + port for reverse proxy
	if !strings.Contains(content, ":8080") {
		t.Errorf("compose content missing port 8080")
	}

	// Must NOT contain herald-proxy sidecar (removed)
	if strings.Contains(content, "herald-proxy-label") {
		t.Errorf("compose should not contain the old herald-proxy sidecar")
	}

	// No acme_ca given: Caddy keeps its default issuer chain.
	if strings.Contains(content, "acme_ca") {
		t.Errorf("compose should omit acme_ca when unset, got:\n%s", content)
	}
}

func TestGenerateComposeContentAcmeCA(t *testing.T) {
	const staging = "https://acme-staging-v02.api.letsencrypt.org/directory"
	content := generateComposeContent("admin@example.com", staging, "deploy.example.com", 8080, nil, nil, nil)
	if !strings.Contains(content, `caddy.acme_ca: "`+staging+`"`) {
		t.Errorf("compose content missing acme_ca label, got:\n%s", content)
	}
}

func TestGenerateComposeContentPort(t *testing.T) {
	content := generateComposeContent("x@x.com", "", "x.com", 9483, nil, nil, nil)
	if !strings.Contains(content, ":9483") {
		t.Errorf("expected port 9483 in compose content")
	}
}

func TestGetDockerGatewayIPFallback(t *testing.T) {
	// On CI/test environments without Docker, should return the fallback
	ip := DockerGatewayIP()
	if ip == "" {
		t.Error("DockerGatewayIP returned empty string")
	}
}

func TestParseCaddyUpstream(t *testing.T) {
	tests := []struct {
		name      string
		container string
		labels    map[string]string
		want      string
	}{
		{
			name:      "direct reverse proxy",
			container: "herald-caddy",
			labels: map[string]string{
				"caddy_0":               "deploy.example.com",
				"caddy_0.reverse_proxy": "172.17.0.1:9483",
			},
			want: "herald-caddy",
		},
		{
			name:      "app container",
			container: "herald-budget-app",
			labels: map[string]string{
				"caddy":               "budget.example.com",
				"caddy.reverse_proxy": "{{upstreams 3000}}",
			},
			want: "herald-budget-app:3000",
		},
		{
			name:      "no upstream info",
			container: "my-app",
			labels: map[string]string{
				"caddy": "app.example.com",
			},
			want: "my-app",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseCaddyUpstream(tt.container, tt.labels)
			if got != tt.want {
				t.Errorf("parseCaddyUpstream() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatUptimeInvalid(t *testing.T) {
	if got := formatUptime("not-a-time"); got != "unknown" {
		t.Errorf("formatUptime(invalid) = %q, want %q", got, "unknown")
	}
}

func TestStockComposeUnchanged(t *testing.T) {
	original, err := os.ReadFile("testdata/stock-compose.yml.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	tmpl := template.Must(template.New("stock").Parse(string(original)))
	var want bytes.Buffer
	err = tmpl.Execute(&want, composeData{AcmeEmail: "ops@example.com", AcmeCA: "https://ca.example.com", DeployDomain: "deploy.example.com", GatewayIP: DockerGatewayIP(), HeraldPort: 9483})
	if err != nil {
		t.Fatal(err)
	}
	got := generateComposeContent("ops@example.com", "https://ca.example.com", "deploy.example.com", 9483, nil, nil, nil)
	if got != want.String() {
		t.Fatalf("stock compose changed:\n%s", got)
	}
}

func TestGenerateDNSCompose(t *testing.T) {
	for _, wildcard := range []string{"", "*.example.com"} {
		t.Run(wildcard, func(t *testing.T) {
			content := generateComposeContent("ops@example.com", "", "deploy.example.com", 9483, &config.TLSConfig{DNS: "hetzner", Wildcard: wildcard}, nil, nil)
			// The provider sits in cert_issuer, not acme_dns: Caddy replaces an
			// issuer's whole DNS challenge config with acme_dns, dropping resolvers.
			for _, want := range []string{"build: .", "HETZNER_API_TOKEN=${HERALD_HETZNER_TOKEN:?}", `caddy.cert_issuer: "acme"`, `caddy.cert_issuer.dns: "hetzner {env.HETZNER_API_TOKEN}"`} {
				if !strings.Contains(content, want) {
					t.Errorf("missing %q", want)
				}
			}
			if strings.Contains(content, "lucaslorentz/caddy-docker-proxy:2.9") {
				t.Fatal("DNS compose uses stock image")
			}
			if wildcard != "" {
				if !strings.Contains(content, `caddy_1: "*.example.com"`) {
					t.Fatal("wildcard configuration missing")
				}
				// Caddy 2.11 rejects auto_https prefer_wildcard and drops every global option with it.
				if strings.Contains(content, "caddy.auto_https") {
					t.Fatal("compose sets auto_https, which Caddy 2.11 rejects")
				}
			} else if strings.Contains(content, "caddy_1:") {
				t.Fatal("unexpected wildcard")
			}
		})
	}
}

func TestGenerateDNSComposeResolvers(t *testing.T) {
	without := generateComposeContent("ops@example.com", "", "", 9483, &config.TLSConfig{DNS: "hetzner"}, nil, nil)
	if strings.Contains(without, "caddy.cert_issuer.resolvers") || strings.Contains(without, "caddy.acme_dns") {
		t.Fatalf("compose without resolvers:\n%s", without)
	}
	with := generateComposeContent("ops@example.com", "", "", 9483, &config.TLSConfig{DNS: "hetzner", Resolvers: []string{"1.1.1.1", "9.9.9.9"}}, nil, nil)
	if !strings.Contains(with, `caddy.cert_issuer.resolvers: "1.1.1.1 9.9.9.9"`) {
		t.Fatalf("resolvers missing:\n%s", with)
	}
}

func TestGenerateDNSComposePropagationDelay(t *testing.T) {
	without := generateComposeContent("ops@example.com", "", "", 9483, &config.TLSConfig{DNS: "hetzner"}, nil, nil)
	if strings.Contains(without, "propagation_delay") {
		t.Fatalf("compose without propagation_delay:\n%s", without)
	}
	with := generateComposeContent("ops@example.com", "", "", 9483, &config.TLSConfig{DNS: "hetzner", PropagationDelay: "30s"}, nil, nil)
	if !strings.Contains(with, `caddy.cert_issuer.propagation_delay: "30s"`) {
		t.Fatalf("propagation_delay missing:\n%s", with)
	}
}

func TestComposeOmitsHeraldSiteWithoutDeployDomain(t *testing.T) {
	got := generateComposeContent("ops@example.com", "", "", 9483, nil, nil, nil)
	if strings.Contains(got, "caddy_0") {
		t.Fatalf("compose has a Herald site without deploy_domain:\n%s", got)
	}
}

func TestComposeRoutes(t *testing.T) {
	sidenote := config.Route{Domain: "note.example.com", Upstream: "192.168.42.12:7300"}
	llama := config.Route{Domain: "llm.example.com", Upstream: "192.168.42.12:8080"}
	tests := []struct {
		name   string
		routes map[string]config.Route
		want   []string
		absent []string
	}{
		{"none", nil, nil, []string{"caddy_2"}},
		{"one", map[string]config.Route{"sidenote": sidenote},
			[]string{`caddy_2: "note.example.com"`, `caddy_2.reverse_proxy: "192.168.42.12:7300"`}, []string{"caddy_3"}},
		{"two in name order", map[string]config.Route{"sidenote": sidenote, "llama": llama},
			[]string{`caddy_2: "llm.example.com"`, `caddy_2.reverse_proxy: "192.168.42.12:8080"`,
				`caddy_3: "note.example.com"`, `caddy_3.reverse_proxy: "192.168.42.12:7300"`}, []string{"caddy_4"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := generateComposeContent("ops@example.com", "", "deploy.example.com", 9483,
				&config.TLSConfig{DNS: "hetzner", Wildcard: "*.example.com"}, tt.routes, nil)
			// The Herald site and the wildcard keep their labels beside the routes.
			for _, want := range append([]string{`caddy_0: "deploy.example.com"`, `caddy_1: "*.example.com"`}, tt.want...) {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in:\n%s", want, got)
				}
			}
			for _, bad := range tt.absent {
				if strings.Contains(got, bad) {
					t.Errorf("unexpected %q in:\n%s", bad, got)
				}
			}
		})
	}
}

// A quadlet stack with a domain has no container to carry labels, so Caddy's
// own container routes it, after the routes. host:<port> becomes the Docker
// gateway, and compose stacks and quadlet stacks without a domain add nothing.
func TestGenerateComposeContent_QuadletStackRoutes(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho 172.30.0.1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	routes := map[string]config.Route{"sidenote": {Domain: "note.example.com", Upstream: "192.168.42.12:7300"}}
	stacks := map[string]config.Stack{
		"stalwart": {Path: "stacks/stalwart", Runtime: config.RuntimeQuadlet, Domain: "mail.example.com", Upstream: "host:8080"},
		"bridge":   {Path: "stacks/bridge", Runtime: config.RuntimeQuadlet, Domain: "bridge.example.com", Upstream: "10.0.0.5:9000"},
		"silent":   {Path: "stacks/silent", Runtime: config.RuntimeQuadlet},
		"wiki":     {Path: "stacks/wiki", Domain: "wiki.example.com"},
	}
	got := generateComposeContent("ops@example.com", "", "deploy.example.com", 9483, nil, routes, stacks)
	for _, want := range []string{
		`caddy_2: "note.example.com"`, `caddy_2.reverse_proxy: "192.168.42.12:7300"`,
		`caddy_3: "bridge.example.com"`, `caddy_3.reverse_proxy: "10.0.0.5:9000"`,
		`caddy_4: "mail.example.com"`, `caddy_4.reverse_proxy: "172.30.0.1:8080"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, bad := range []string{"caddy_5", "wiki.example.com"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q in:\n%s", bad, got)
		}
	}
}

// Switching back to server.proxy: docker starts the Docker caddy that the
// Quadlet switch stopped with restart=no. Start must put restart=always back,
// or the next reboot leaves the server without Caddy.
func TestStart_DockerRestoresRestartPolicy(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
case "$1" in
 network) if [ "$3" = bridge ]; then echo 172.17.0.1; fi ;;
 ps) echo container ;;
esac
`, log)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := &CaddyManager{
		Config: &config.Config{Server: config.Server{ServicesDir: dir, AcmeEmail: "ops@example.com"},
			Stacks: map[string]config.Stack{"app": {Path: "stacks/app", Domain: "app.example.com"}}},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(data)
	up := strings.Index(calls, " up -d")
	update := strings.Index(calls, "update --restart=always herald-caddy")
	if up < 0 || update < up {
		t.Fatalf("want compose up, then docker update --restart=always, got:\n%s", calls)
	}
}

// fakeNetworkDocker fakes a server without the caddy network. create is the
// shell that answers `docker network create`.
func fakeNetworkDocker(t *testing.T, create string) (log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "docker.log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\ncase \"$2\" in\n inspect) exit 1 ;;\n create) %s ;;\nesac\n", log, create)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// Without IPv6 on the network, every IPv6 visitor reaches the apps with the
// gateway's address.
func TestEnsureNetwork_CreatesItWithIPv6(t *testing.T) {
	log := fakeNetworkDocker(t, "true")
	if err := EnsureNetwork(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	if want := "network inspect caddy\nnetwork create --ipv6 caddy\n"; string(calls) != want {
		t.Errorf("docker calls:\n%swant:\n%s", calls, want)
	}
}

// Docker before 27 has no IPv6 addresses to give out by itself. A server on IPv4
// alone is better than one without a proxy.
func TestEnsureNetwork_FallsBackToIPv4(t *testing.T) {
	log := fakeNetworkDocker(t, `case "$*" in *--ipv6*) echo "could not find an available IPv6 pool" >&2; exit 1 ;; esac`)
	if err := EnsureNetwork(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	if !strings.HasSuffix(string(calls), "network create --ipv6 caddy\nnetwork create caddy\n") {
		t.Errorf("docker calls:\n%s", calls)
	}
}

// The files are new and Caddy still runs with the old ones: a sync must try again.
func TestStart_FailureStaysStale(t *testing.T) {
	savedTimeout, savedPoll := startTimeout, startPoll
	t.Cleanup(func() { startTimeout, startPoll = savedTimeout, savedPoll })
	startTimeout, startPoll = 20*time.Millisecond, time.Millisecond

	for name, broken := range map[string]string{
		"compose up fails":     ` compose) exit 1 ;; ps) echo container ;;`,
		"caddy does not run":   ` ps) ;;`,
		"restart policy fails": ` update) exit 1 ;; ps) echo container ;;`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			docker := func(cases string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\ncase \"$1\" in\n"+cases+"\nesac\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			m := &CaddyManager{Config: &config.Config{Server: config.Server{ServicesDir: dir}}, Logger: slog.New(slog.DiscardHandler)}
			docker(broken)
			if err := m.Start(t.Context()); err == nil {
				t.Fatal("Start reports success")
			}
			if !m.ComposeStale() {
				t.Error("the next sync would leave it alone")
			}
			docker(` ps) echo container ;;`)
			if err := m.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if m.ComposeStale() {
				t.Error("still stale after a start that worked")
			}
		})
	}
}
