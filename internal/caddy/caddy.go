package caddy

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/runner"
)

//go:embed compose.yml.tmpl
var composeTemplate string

//go:embed Dockerfile
var dockerfile string

const HetznerTokenKey = "herald/hetzner_token"

// SecretStore supplies the DNS credential without coupling Caddy to age storage.
type SecretStore interface {
	Get(string) (string, error)
}

var composeTmpl = template.Must(template.New("compose").Parse(composeTemplate))

const (
	caddyNetwork       = "caddy"
	caddyContainerName = "herald-caddy"

	// ProjectName is the compose project Herald runs Caddy under.
	ProjectName = "herald-caddy"
)

// CaddyManager manages the Caddy reverse proxy lifecycle.
type CaddyManager struct {
	Config     *config.Config
	Logger     *slog.Logger
	HeraldPort int
	Secrets    SecretStore
}

// UsesDocker reports whether Caddy runs as caddy-docker-proxy in Docker, the
// default. With server.proxy: quadlet it runs as a rootless Quadlet unit with
// a Caddyfile herald writes, and the server needs no Docker for it.
func (m *CaddyManager) UsesDocker() bool {
	return m.Config == nil || !m.Config.Server.ProxyIsQuadlet()
}

// CaddyStatus holds the current state of Caddy and its proxied domains.
type CaddyStatus struct {
	Running bool
	Uptime  string
	Email   string
	Domains []ProxiedDomain
}

// ProxiedDomain represents a domain being proxied by Caddy.
type ProxiedDomain struct {
	Domain   string
	Upstream string
}

func (m *CaddyManager) composeFilePath() string {
	return filepath.Join(m.Config.Server.ServicesDir, "caddy", "compose.yml")
}

// EnsureNetwork creates the caddy Docker network if it doesn't exist. It has IPv6:
// without it, Docker relays IPv6 clients through a process of its own, and every one
// of them reaches Caddy and the apps with the address of the network's gateway.
func EnsureNetwork(ctx context.Context, logger *slog.Logger) error {
	cmd := exec.CommandContext(ctx, "docker", "network", "inspect", caddyNetwork)
	if err := cmd.Run(); err == nil {
		return nil
	}
	err := runner.RunCmd(ctx, logger, "", "docker", "network", "create", "--ipv6", caddyNetwork)
	if err == nil {
		return nil
	}
	// Docker before 27 picks no IPv6 subnet by itself, and a kernel can have IPv6
	// off. A proxy for IPv4 alone is better than none.
	logger.Warn("creating the caddy network without IPv6", "error", err)
	return runner.RunCmd(ctx, logger, "", "docker", "network", "create", caddyNetwork)
}

// Network reports whether the caddy Docker network exists and has IPv6. Read-only:
// unlike EnsureNetwork it never creates the network, so it is safe for diagnosis.
func Network(ctx context.Context) (exists, ipv6 bool) {
	out, err := runCmdOutput(ctx, "docker", "network", "inspect", caddyNetwork, "--format", "{{.EnableIPv6}}")
	return err == nil, strings.TrimSpace(out) == "true"
}

// EnsureNetwork creates the caddy Docker network. Quadlet mode has no Docker
// network: Caddy runs on the host network.
func (m *CaddyManager) EnsureNetwork(ctx context.Context) error {
	if !m.UsesDocker() {
		return nil
	}
	return EnsureNetwork(ctx, m.Logger)
}

// composeContent renders the compose file for the current config, and returns
// the DNS token it needs ("" for the stock image).
func (m *CaddyManager) composeContent() (content, token string) {
	token = m.dnsToken()
	var tls *config.TLSConfig
	if token != "" {
		tls = m.Config.Server.TLS
	}
	return generateComposeContent(m.Config.Server.AcmeEmail, m.Config.Server.AcmeCA,
		m.Config.Server.DeployDomain, m.HeraldPort, tls, m.Config.Routes, m.Config.Stacks), token
}

// ComposeStale reports whether the files on disk differ from the ones the
// current config renders, so a running Caddy needs Start to pick up the
// change: the compose file, or in Quadlet mode the Caddyfile and units.
func (m *CaddyManager) ComposeStale() bool {
	if !m.UsesDocker() {
		return m.quadletStale()
	}
	if m.unapplied() {
		return true
	}
	want, _ := m.composeContent()
	have, err := os.ReadFile(m.composeFilePath())
	return err != nil || string(have) != want
}

// How long Start waits for the Docker Caddy, and how often it looks. Tests shorten
// them.
var startTimeout, startPoll = 30 * time.Second, 2 * time.Second

// The files say what Caddy should run, not what it runs: if the start fails after
// they are written, the next sync would see no difference. A marker beside them
// lasts from before the first write until Caddy runs with them.
func (m *CaddyManager) unappliedFile() string {
	return filepath.Join(m.Config.Server.ServicesDir, "caddy", ".unapplied")
}

func (m *CaddyManager) unapplied() bool {
	_, err := os.Lstat(m.unappliedFile())
	return err == nil
}

func (m *CaddyManager) beginApply() error {
	if err := os.MkdirAll(filepath.Dir(m.unappliedFile()), 0755); err != nil {
		return fmt.Errorf("creating caddy dir: %w", err)
	}
	if err := os.WriteFile(m.unappliedFile(), nil, 0644); err != nil {
		return fmt.Errorf("marking caddy's new files: %w", err)
	}
	return nil
}

func (m *CaddyManager) endApply() error {
	if err := os.Remove(m.unappliedFile()); err != nil {
		return fmt.Errorf("unmarking caddy's new files: %w", err)
	}
	return nil
}

// Start ensures the network exists, writes the compose file, and starts Caddy.
// In Quadlet mode it writes the Caddyfile and units and restarts the service.
func (m *CaddyManager) Start(ctx context.Context) error {
	if !m.UsesDocker() {
		return m.startQuadlet(ctx)
	}
	if err := m.EnsureNetwork(ctx); err != nil {
		return fmt.Errorf("ensuring caddy network: %w", err)
	}

	composePath := m.composeFilePath()
	if err := os.MkdirAll(filepath.Dir(composePath), 0755); err != nil {
		return fmt.Errorf("creating caddy dir: %w", err)
	}

	if err := m.beginApply(); err != nil {
		return err
	}
	content, token := m.composeContent()
	if err := os.WriteFile(composePath, []byte(content), 0644); err != nil {
		return fmt.Errorf("writing compose file: %w", err)
	}

	if token != "" {
		if err := os.WriteFile(filepath.Join(filepath.Dir(composePath), "Dockerfile"), []byte(dockerfile), 0644); err != nil {
			return fmt.Errorf("writing caddy Dockerfile: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, "docker", "compose", "-f", composePath, "-p", ProjectName, "up", "-d")
	if token != "" {
		cmd.Args = append(cmd.Args, "--build")
	}
	cmd.Env = append(os.Environ(), "HERALD_HETZNER_TOKEN="+token)
	err := runner.RunExecCmd(ctx, m.Logger, cmd)
	if err != nil {
		if strings.Contains(err.Error(), "address already in use") {
			return fmt.Errorf("ports 80/443 are in use. Stop the existing proxy (nginx-proxy?) before starting Caddy")
		}
		return err
	}
	// A switch to server.proxy: quadlet turned the restart policy off (see
	// retireDockerCaddy), and compose up only starts the stopped container
	// without restoring it. Put back what the compose file says, or a reboot
	// leaves the server without Caddy.
	if out, err := exec.CommandContext(ctx, "docker", "update", "--restart=always", caddyContainerName).CombinedOutput(); err != nil {
		return fmt.Errorf("restoring caddy's restart policy: %w: %s", err, strings.TrimSpace(string(out)))
	}

	for deadline := time.Now().Add(startTimeout); ; {
		if running, _ := m.IsRunning(ctx); running {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("caddy is not running %s after its start; look at: docker logs %s", startTimeout, caddyContainerName)
		}
		time.Sleep(startPoll)
	}
	if err := m.endApply(); err != nil {
		return err
	}
	m.Logger.Info("caddy started", "ports", ":80/:443", "acme_email", m.Config.Server.AcmeEmail)
	return nil
}

// Stop tears down the Caddy compose stack without removing the network or volumes.
func (m *CaddyManager) Stop(ctx context.Context) error {
	if !m.UsesDocker() {
		return m.stopQuadlet(ctx)
	}
	composePath := m.composeFilePath()
	cmd := exec.CommandContext(ctx, "docker", "compose", "-f", composePath, "-p", ProjectName, "down")
	// Compose interpolates environment even for down; no credential is needed.
	cmd.Env = append(os.Environ(), "HERALD_HETZNER_TOKEN=unused")
	if err := runner.RunExecCmd(ctx, m.Logger, cmd); err != nil {
		return err
	}
	m.Logger.Info("caddy stopped")
	return nil
}

// IsRunning reports whether the herald-caddy container is running.
func (m *CaddyManager) IsRunning(ctx context.Context) (bool, error) {
	if !m.UsesDocker() {
		return m.isRunningQuadlet(ctx)
	}
	out, err := runCmdOutput(ctx, "docker", "ps", "-q", "--filter", "name=^"+caddyContainerName+"$", "--filter", "status=running")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

// Status returns the current Caddy state and proxied domain list.
func (m *CaddyManager) Status(ctx context.Context) (*CaddyStatus, error) {
	s := &CaddyStatus{Email: m.Config.Server.AcmeEmail}

	running, err := m.IsRunning(ctx)
	if err != nil {
		return nil, fmt.Errorf("checking running state: %w", err)
	}
	s.Running = running

	if !m.UsesDocker() {
		if running {
			s.Uptime = quadletUptime(ctx)
		}
		s.Domains = m.quadletDomains()
		return s, nil
	}

	if running {
		out, err := runCmdOutput(ctx, "docker", "inspect", "--format", "{{.State.StartedAt}}", caddyContainerName)
		if err == nil {
			s.Uptime = formatUptime(strings.TrimSpace(out))
		}
	}

	domains, err := m.listProxiedDomains(ctx)
	if err != nil {
		m.Logger.Warn("could not list proxied domains", "error", err)
	}
	s.Domains = domains

	return s, nil
}

// labelledSite matches the labels that open a site: caddy, caddy_0, caddy_1.
var labelledSite = regexp.MustCompile(`^caddy(_\d+)?$`)

// LabelledHosts lists the host names that running containers ask the Docker Caddy
// to serve. A compose file can name more of them than config.yml knows.
func LabelledHosts(ctx context.Context) ([]string, error) {
	out, err := runCmdOutput(ctx, "docker", "ps", "-q", "--no-trunc")
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(out)
	if len(ids) == 0 {
		return nil, nil
	}
	out, err = runCmdOutput(ctx, "docker", append([]string{"inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var containers []struct {
		Config struct{ Labels map[string]string }
	}
	if err := json.Unmarshal([]byte(out), &containers); err != nil {
		return nil, fmt.Errorf("parsing docker inspect: %w", err)
	}
	var hosts []string
	for _, c := range containers {
		for key, sites := range c.Config.Labels {
			if !labelledSite.MatchString(key) {
				continue
			}
			for _, site := range strings.FieldsFunc(sites, func(r rune) bool { return r == ',' || r == ' ' }) {
				_, host, found := strings.Cut(site, "://")
				if !found {
					host = site
				}
				host, _, _ = strings.Cut(host, "/")
				host, _, _ = strings.Cut(host, ":")
				hosts = append(hosts, strings.ToLower(host))
			}
		}
	}
	return hosts, nil
}

func (m *CaddyManager) listProxiedDomains(ctx context.Context) ([]ProxiedDomain, error) {
	out, err := runCmdOutput(ctx, "docker", "ps", "--filter", "network=caddy", "-q", "--no-trunc")
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(strings.TrimSpace(out))
	if len(ids) == 0 {
		return nil, nil
	}

	args := append([]string{"inspect"}, ids...)
	out, err = runCmdOutput(ctx, "docker", args...)
	if err != nil {
		return nil, err
	}

	type containerInfo struct {
		Name   string `json:"Name"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}

	var containers []containerInfo
	if err := json.Unmarshal([]byte(out), &containers); err != nil {
		return nil, fmt.Errorf("parsing docker inspect: %w", err)
	}

	var domains []ProxiedDomain
	for _, c := range containers {
		domain, ok := c.Config.Labels["caddy"]
		if !ok || domain == "" {
			continue
		}
		name := strings.TrimPrefix(c.Name, "/")
		domains = append(domains, ProxiedDomain{
			Domain:   domain,
			Upstream: parseCaddyUpstream(name, c.Config.Labels),
		})
	}
	return domains, nil
}

var upstreamsPortRe = regexp.MustCompile(`\{\{upstreams\s+(\d+)\}\}`)

func parseCaddyUpstream(containerName string, labels map[string]string) string {
	if to, ok := labels["caddy.reverse_proxy.to"]; ok {
		to = strings.Replace(to, "host.docker.internal:", "host:", 1)
		return to + " (herald)"
	}
	if rp, ok := labels["caddy.reverse_proxy"]; ok {
		if m := upstreamsPortRe.FindStringSubmatch(rp); len(m) >= 2 {
			return containerName + ":" + m[1]
		}
	}
	return containerName
}

func formatUptime(startedAt string) string {
	t, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return "unknown"
	}
	d := time.Since(t)
	switch {
	case d >= 24*time.Hour:
		days := int(d.Hours() / 24)
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	case d >= time.Hour:
		hours := int(d.Hours())
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	default:
		mins := int(d.Minutes())
		if mins <= 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", mins)
	}
}

// firstRouteLabel is the first caddy_N index for routes: caddy_0 is the Herald
// site and caddy_1 the wildcard.
const firstRouteLabel = 2

type composeRoute struct {
	Index    int
	Domain   string
	Upstream string
}

type composeData struct {
	DNS              bool
	Wildcard         string
	Resolvers        string // space-separated, as Caddy's resolvers directive takes them
	PropagationDelay string
	AcmeEmail        string
	AcmeCA           string
	DeployDomain     string
	GatewayIP        string
	HeraldPort       int
	Routes           []composeRoute
}

// hostUpstreamPrefix marks an upstream on this machine ("host:<port>"), the
// same keyword compose.HostUpstream names; caddy may not import compose.
const hostUpstreamPrefix = "host:"

// composeRoutes turns every route, then every quadlet stack with a domain,
// into a Caddy site. Each group is numbered in name order, so the labels stay
// stable between syncs. A quadlet stack runs outside Docker and has no
// container to carry labels, so Caddy's own container carries them, as for a
// route. Its "host:<port>" upstream becomes gatewayIP:<port>, the address
// Caddy's container reaches the host on.
func composeRoutes(routes map[string]config.Route, stacks map[string]config.Stack, gatewayIP string) []composeRoute {
	var out []composeRoute
	add := func(domain, upstream string) {
		if port, ok := strings.CutPrefix(upstream, hostUpstreamPrefix); ok {
			upstream = gatewayIP + ":" + port
		}
		out = append(out, composeRoute{Index: firstRouteLabel + len(out), Domain: domain, Upstream: upstream})
	}
	for _, name := range slices.Sorted(maps.Keys(routes)) {
		add(routes[name].Domain, routes[name].Upstream)
	}
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		if stack := stacks[name]; stack.RoutesToUpstream() && stack.Domain != "" {
			add(stack.Domain, stack.Upstream)
		}
	}
	return out
}

func generateComposeContent(acmeEmail, acmeCA, deployDomain string, heraldPort int, tls *config.TLSConfig, routes map[string]config.Route, stacks map[string]config.Stack) string {
	var buf bytes.Buffer
	gatewayIP := DockerGatewayIP()
	data := composeData{
		AcmeEmail:    acmeEmail,
		AcmeCA:       acmeCA,
		DeployDomain: deployDomain,
		GatewayIP:    gatewayIP,
		HeraldPort:   heraldPort,
		Routes:       composeRoutes(routes, stacks, gatewayIP),
	}
	if tls != nil {
		data.DNS = true
		data.Wildcard = tls.Wildcard
		data.Resolvers = strings.Join(tls.Resolvers, " ")
		data.PropagationDelay = tls.PropagationDelay
	}
	if err := composeTmpl.Execute(&buf, data); err != nil {
		// Template is embedded and tested — this should never fail.
		panic(fmt.Sprintf("caddy compose template: %v", err))
	}
	return buf.String()
}

func (m *CaddyManager) dnsToken() string {
	if m.Config == nil || m.Config.Server.TLS == nil || m.Config.Server.TLS.DNS != "hetzner" || m.Secrets == nil {
		return ""
	}
	token, err := m.Secrets.Get(HetznerTokenKey)
	if err != nil {
		return ""
	}
	return token
}

// DNSWarning explains why configured DNS-01 cannot be enabled.
func (m *CaddyManager) DNSWarning() string {
	if m.Config != nil && m.Config.Server.TLS != nil && m.dnsToken() == "" {
		return "DNS-01 is inactive: missing or unreadable " + HetznerTokenKey + "; certificates are the operator's responsibility"
	}
	return ""
}

// DockerGatewayIP returns the gateway IP of the default Docker bridge network.
// This is the IP containers use to reach services on the host.
func DockerGatewayIP() string {
	out, err := exec.Command("docker", "network", "inspect", "bridge",
		"--format", "{{range .IPAM.Config}}{{.Gateway}}{{end}}").Output()
	if err == nil {
		ip := strings.TrimSpace(string(out))
		if ip != "" {
			return ip
		}
	}
	// Fallback: typical Docker bridge gateway
	return "172.17.0.1"
}

func runCmdOutput(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return string(out), nil
}
