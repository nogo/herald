package caddy

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nogo/herald/internal/systemd"
)

// Quadlet mode: on a server without compose stacks, Caddy runs as a rootless
// Quadlet unit in the herald user's systemd manager, on the host network, from
// a Caddyfile herald writes. No container socket is mounted: Caddy learns its
// sites from that file, not from Docker labels.

//go:embed Dockerfile.hetzner
var hetznerDockerfile string

const (
	// quadletImage is the stock image, used when DNS-01 is off.
	quadletImage = "docker.io/library/caddy:2.11.4"
	// quadletBuildTag names the locally built image with the Hetzner DNS module.
	quadletBuildTag = "localhost/herald-caddy:2.11.4-hetzner"
	// quadletService is the service Quadlet generates for herald-caddy.container.
	quadletService = "herald-caddy.service"
	// quadletBuildService is the oneshot Quadlet generates for herald-caddy.build.
	quadletBuildService = "herald-caddy-build.service"
	// quadletTokenSecret is the Podman secret holding the Hetzner API token.
	quadletTokenSecret = "herald-caddy.hetzner_token"
)

// quadletUnitDir holds herald-caddy's Quadlet files, beside the stacks' dir.
func quadletUnitDir() (string, error) {
	dir, err := systemd.QuadletDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "herald-caddy"), nil
}

// quadletInstalled reports whether Caddy runs as a Quadlet unit here. The
// package-level certificate helpers have no config, so they ask the disk.
func quadletInstalled() bool {
	dir, err := quadletUnitDir()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "herald-caddy.container"))
	return err == nil
}

// caddyDir is where the Caddyfile, the DNS Dockerfile and the token
// fingerprint live: the same directory the compose mode uses.
func (m *CaddyManager) caddyDir() string {
	return filepath.Join(m.Config.Server.ServicesDir, "caddy")
}

// caddySite is one site block: a domain and what Caddy does with it.
type caddySite struct {
	Domain   string
	Upstream string // reverse_proxy target; empty means respond 404
}

// quadletSites lists every site in a fixed order: Herald's own site, the
// wildcard, routes by name, then Quadlet stacks with a domain by name. Caddy
// runs on the host network, so a "host:<port>" upstream is 127.0.0.1:<port>.
func (m *CaddyManager) quadletSites(dns bool) []caddySite {
	cfg := m.Config
	var sites []caddySite
	if cfg.Server.DeployDomain != "" {
		sites = append(sites, caddySite{Domain: cfg.Server.DeployDomain, Upstream: "127.0.0.1:" + strconv.Itoa(m.HeraldPort)})
	}
	// As in compose mode, the wildcard exists only with DNS-01: without it the
	// wildcard certificate cannot be issued.
	if dns && cfg.Server.TLS != nil && cfg.Server.TLS.Wildcard != "" {
		sites = append(sites, caddySite{Domain: cfg.Server.TLS.Wildcard})
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Routes)) {
		sites = append(sites, caddySite{Domain: cfg.Routes[name].Domain, Upstream: cfg.Routes[name].Upstream})
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Stacks)) {
		stack := cfg.Stacks[name]
		if !stack.RoutesToUpstream() || stack.Domain == "" {
			continue
		}
		upstream := stack.Upstream
		if port, ok := strings.CutPrefix(upstream, hostUpstreamPrefix); ok {
			upstream = "127.0.0.1:" + port
		}
		sites = append(sites, caddySite{Domain: stack.Domain, Upstream: upstream})
	}
	return sites
}

// caddyfileToken rejects a value that would break out of its place in the
// Caddyfile. Config values come from the server repo, but a stray space or brace
// should fail loudly instead of producing a different config.
func caddyfileToken(field, v string) error {
	if v == "" || strings.ContainsAny(v, " \t\r\n{}#\"`") {
		return fmt.Errorf("caddy: %s %q cannot be written to a Caddyfile", field, v)
	}
	return nil
}

// renderCaddyfile renders the Caddyfile for the current config. dns turns on
// the Hetzner DNS-01 issuer, which reads the token from the environment.
func (m *CaddyManager) renderCaddyfile(dns bool) (string, error) {
	srv := m.Config.Server
	var b strings.Builder
	b.WriteString("{\n")
	if err := caddyfileToken("acme_email", srv.AcmeEmail); err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "\temail %s\n", srv.AcmeEmail)
	if srv.AcmeCA != "" {
		if err := caddyfileToken("acme_ca", srv.AcmeCA); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "\tacme_ca %s\n", srv.AcmeCA)
	}
	if dns {
		// One explicit issuer, as in compose mode: acme_dns would drop resolvers.
		b.WriteString("\tcert_issuer acme {\n\t\tdns hetzner {env.HETZNER_API_TOKEN}\n")
		if tls := srv.TLS; tls != nil {
			for _, r := range tls.Resolvers {
				if err := caddyfileToken("resolver", r); err != nil {
					return "", err
				}
			}
			if len(tls.Resolvers) > 0 {
				fmt.Fprintf(&b, "\t\tresolvers %s\n", strings.Join(tls.Resolvers, " "))
			}
			if tls.PropagationDelay != "" {
				if err := caddyfileToken("propagation_delay", tls.PropagationDelay); err != nil {
					return "", err
				}
				fmt.Fprintf(&b, "\t\tpropagation_delay %s\n", tls.PropagationDelay)
			}
		}
		b.WriteString("\t}\n")
	}
	b.WriteString("}\n")

	for _, s := range m.quadletSites(dns) {
		if err := caddyfileToken("domain", s.Domain); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "\n%s {\n", s.Domain)
		if s.Upstream == "" {
			b.WriteString("\trespond 404\n")
		} else {
			if err := caddyfileToken("upstream", s.Upstream); err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "\treverse_proxy %s\n", s.Upstream)
		}
		b.WriteString("}\n")
	}
	return b.String(), nil
}

// renderContainerUnit renders herald-caddy.container.
func (m *CaddyManager) renderContainerUnit(dns bool) string {
	image := quadletImage
	if dns {
		image = "herald-caddy.build"
	}
	var b strings.Builder
	b.WriteString("# Written by herald. Edits are overwritten on the next sync.\n")
	b.WriteString("[Unit]\nDescription=Herald Caddy reverse proxy\n\n")
	b.WriteString("[Container]\n")
	b.WriteString("ContainerName=" + caddyContainerName + "\n")
	b.WriteString("Image=" + image + "\n")
	// The host network keeps client IPs and reaches upstreams on 127.0.0.1.
	b.WriteString("Network=host\n")
	b.WriteString("Volume=herald-caddy-data:/data\n")
	b.WriteString("Volume=herald-caddy-config:/config\n")
	b.WriteString("Volume=" + filepath.Join(m.caddyDir(), "Caddyfile") + ":/etc/caddy/Caddyfile:ro,Z\n")
	if dns {
		b.WriteString("Secret=" + quadletTokenSecret + ",type=env,target=HETZNER_API_TOKEN\n")
	}
	b.WriteString("\n[Service]\nRestart=always\n\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

// renderBuildUnit renders herald-caddy.build, which builds Caddy with the
// Hetzner DNS module from the Dockerfile in caddyDir.
func (m *CaddyManager) renderBuildUnit() string {
	var b strings.Builder
	b.WriteString("# Written by herald. Edits are overwritten on the next sync.\n")
	b.WriteString("[Build]\n")
	b.WriteString("ImageTag=" + quadletBuildTag + "\n")
	b.WriteString("File=" + filepath.Join(m.caddyDir(), "Dockerfile.hetzner") + "\n")
	b.WriteString("SetWorkingDirectory=" + m.caddyDir() + "\n")
	// xcaddy compiles Caddy; that takes minutes, far past the default timeout.
	b.WriteString("\n[Service]\nTimeoutStartSec=900\n")
	return b.String()
}

// quadletFiles is everything quadlet mode writes, keyed by absolute path. A
// nil value means the file must not exist (the DNS files without DNS-01).
// The token fingerprint makes a rotated token count as a change, so Start
// re-stores the secret and restarts; the token itself is never written.
func (m *CaddyManager) quadletFiles(token string) (map[string][]byte, error) {
	unitDir, err := quadletUnitDir()
	if err != nil {
		return nil, err
	}
	dns := token != ""
	caddyfile, err := m.renderCaddyfile(dns)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{
		filepath.Join(m.caddyDir(), "Caddyfile"):          []byte(caddyfile),
		filepath.Join(unitDir, "herald-caddy.container"):  []byte(m.renderContainerUnit(dns)),
		filepath.Join(m.caddyDir(), "Dockerfile.hetzner"): nil,
		filepath.Join(m.caddyDir(), "token.sha256"):       nil,
		filepath.Join(unitDir, "herald-caddy.build"):      nil,
	}
	if dns {
		sum := sha256.Sum256([]byte(token))
		files[filepath.Join(m.caddyDir(), "Dockerfile.hetzner")] = []byte(hetznerDockerfile)
		files[filepath.Join(m.caddyDir(), "token.sha256")] = []byte(hex.EncodeToString(sum[:]) + "\n")
		files[filepath.Join(unitDir, "herald-caddy.build")] = []byte(m.renderBuildUnit())
	}
	return files, nil
}

// changedFiles returns the paths whose content on disk differs from want,
// sorted. A file that should be absent counts when it exists.
func changedFiles(want map[string][]byte) []string {
	var changed []string
	for _, path := range slices.Sorted(maps.Keys(want)) {
		have, err := os.ReadFile(path)
		exists := err == nil
		switch {
		case want[path] == nil && exists:
			changed = append(changed, path)
		case want[path] != nil && (!exists || string(have) != string(want[path])):
			changed = append(changed, path)
		}
	}
	return changed
}

func (m *CaddyManager) quadletStale() bool {
	files, err := m.quadletFiles(m.dnsToken())
	return err != nil || m.unapplied() || len(changedFiles(files)) > 0
}

// startQuadlet writes the Caddyfile and units, stores the DNS token as a
// Podman secret, and restarts Caddy. Unchanged files and a running service
// mean there is nothing to do.
func (m *CaddyManager) startQuadlet(ctx context.Context) error {
	token := m.dnsToken()
	files, err := m.quadletFiles(token)
	if err != nil {
		return err
	}
	changed := changedFiles(files)
	running, _ := m.isRunningQuadlet(ctx)
	retry := m.unapplied()
	if len(changed) == 0 && running && !retry {
		return nil
	}
	if err := m.beginApply(); err != nil {
		return err
	}

	rebuild := retry && token != "" // nobody knows how far the last one got
	for _, path := range changed {
		if files[path] == nil {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("removing %s: %w", path, err)
			}
			continue
		}
		if err := writeFileAtomic(path, files[path]); err != nil {
			return err
		}
		if base := filepath.Base(path); base == "Dockerfile.hetzner" || base == "herald-caddy.build" {
			rebuild = true
		}
	}

	if token != "" {
		// The token reaches Podman on stdin only: never argv, never a file.
		cmd := systemd.UserCommand(ctx, "systemd-run", "--user", "--wait", "--pipe", "--quiet",
			"podman", "secret", "create", "--replace", quadletTokenSecret, "-")
		cmd.Stdin = strings.NewReader(token)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("storing the Hetzner token as a podman secret: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}

	if err := m.retireDockerCaddy(ctx); err != nil {
		return err
	}
	if err := userSystemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if rebuild {
		if err := userSystemctl(ctx, "restart", quadletBuildService); err != nil {
			return fmt.Errorf("building caddy with the Hetzner DNS module: %w", err)
		}
	}
	if err := userSystemctl(ctx, "restart", quadletService); err != nil {
		return fmt.Errorf("starting caddy (see journalctl --user -u %s; ports 80/443 need net.ipv4.ip_unprivileged_port_start=80): %w", quadletService, err)
	}
	if err := m.endApply(); err != nil {
		return err
	}
	m.Logger.Info("caddy started", "runtime", "quadlet", "ports", ":80/:443", "acme_email", m.Config.Server.AcmeEmail)
	return nil
}

// retireDockerCaddy stops a caddy-docker-proxy container left from before
// server.proxy: quadlet, which would otherwise keep ports 80/443. It turns off
// the container's restart policy first, because restart: always would bring it
// back on the next boot. Container and volumes stay, so setting the proxy back
// to docker restores it with its certificates.
func (m *CaddyManager) retireDockerCaddy(ctx context.Context) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil
	}
	out, err := exec.CommandContext(ctx, "docker", "ps", "-q", "--filter", "name=^"+caddyContainerName+"$").Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		// No Docker daemon reachable, or no running Docker Caddy: nothing holds the ports.
		return nil
	}
	for _, args := range [][]string{
		{"update", "--restart=no", caddyContainerName},
		{"stop", caddyContainerName},
	} {
		if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("stopping the Docker caddy before the Quadlet one (docker %s): %w: %s", args[0], err, strings.TrimSpace(string(out)))
		}
	}
	m.Logger.Info("stopped the Docker caddy; its container and volumes are kept", "container", caddyContainerName)
	return nil
}

func (m *CaddyManager) stopQuadlet(ctx context.Context) error {
	if err := userSystemctl(ctx, "stop", quadletService); err != nil {
		return err
	}
	m.Logger.Info("caddy stopped", "runtime", "quadlet")
	return nil
}

// isRunningQuadlet asks systemd whether the Caddy service is active. An
// inactive service exits non-zero; that is an answer, not an error.
func (m *CaddyManager) isRunningQuadlet(ctx context.Context) (bool, error) {
	out, err := systemd.UserCommand(ctx, "systemctl", "--user", "is-active", quadletService).Output()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return false, fmt.Errorf("systemctl --user is-active: %w", err)
	}
	return strings.TrimSpace(string(out)) == "active", nil
}

// quadletUptime reads when the Caddy service last became active.
func quadletUptime(ctx context.Context) string {
	out, err := systemd.UserCommand(ctx, "systemctl", "--user", "show", "-p", "ActiveEnterTimestamp",
		"--value", "--timestamp=unix", quadletService).Output()
	if err != nil {
		return "unknown"
	}
	secs, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(string(out)), "@"), 10, 64)
	if err != nil || secs == 0 {
		return "unknown"
	}
	return formatUptime(time.Unix(secs, 0).Format(time.RFC3339Nano))
}

// quadletDomains reports the sites the Caddyfile serves.
func (m *CaddyManager) quadletDomains() []ProxiedDomain {
	var out []ProxiedDomain
	for _, s := range m.quadletSites(m.dnsToken() != "") {
		upstream := s.Upstream
		if upstream == "" {
			upstream = "respond 404"
		}
		out = append(out, ProxiedDomain{Domain: s.Domain, Upstream: upstream})
	}
	return out
}

func userSystemctl(ctx context.Context, args ...string) error {
	out, err := systemd.UserCommand(ctx, "systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// writeFileAtomic writes data through a temp file in the same directory.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// containerCmd runs a container engine command against the Caddy container:
// podman through the user manager in Quadlet mode (a direct podman call fails
// inside herald.service's sandbox), docker otherwise.
func containerCmd(ctx context.Context, args ...string) *exec.Cmd {
	if quadletInstalled() {
		return systemd.UserCommand(ctx, "systemd-run",
			append([]string{"--user", "--wait", "--pipe", "--quiet", "podman"}, args...)...)
	}
	return exec.CommandContext(ctx, "docker", args...)
}
