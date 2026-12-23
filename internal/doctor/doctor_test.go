package doctor

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/secrets"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/deployer"
	"github.com/nogo/herald/internal/maintenance"
)

func TestRenderHealthyGroupsByCategory(t *testing.T) {
	di := &Diagnosis{
		Checks: []Check{
			{Category: catSystem, Label: "docker", Severity: SeverityOK},
			{Category: catSystem, Label: "git", Severity: SeverityOK},
			{Category: catCaddy, Label: "running", Severity: SeverityOK},
		},
	}
	var sb strings.Builder
	di.RenderProblems(&sb)
	di.RenderDetails(&sb)
	out := sb.String()

	for _, want := range []string{
		"✓ Healthy · 3 checks passed",
		"System",
		"docker · git",
		"Caddy",
		"running",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q\n---\n%s", want, out)
		}
	}
	// Healthy output has no problem sections.
	if strings.Contains(out, "Needs attention") || strings.Contains(out, "Warnings") {
		t.Errorf("healthy diagnosis should not show problem sections:\n%s", out)
	}
}

func TestRenderProblemsWithFixAndVerdict(t *testing.T) {
	di := &Diagnosis{
		Checks: []Check{
			{Category: catSystem, Label: "docker", Severity: SeverityOK},
			{Category: catStacks, Label: "blog: missing required secret", Severity: SeverityAttention,
				Detail: "blog/db_password", Fix: "herald secret set blog/db_password"},
			{Category: catStacks, Label: "old-wiki: orphan", Severity: SeverityWarning,
				Detail: "running but not in config", Fix: "herald down old-wiki"},
		},
	}
	var sb strings.Builder
	di.RenderProblems(&sb)
	di.RenderDetails(&sb)
	out := sb.String()

	for _, want := range []string{
		"✗ 1 need attention · 1 warning(s) · 1 ok",
		"Needs attention",
		"blog: missing required secret",
		"→ herald secret set blog/db_password",
		"Warnings",
		"old-wiki: orphan",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q\n---\n%s", want, out)
		}
	}
	// Ordering: verdict, then Needs attention before Warnings.
	if strings.Index(out, "Needs attention") > strings.Index(out, "Warnings") {
		t.Error("Needs attention should precede Warnings")
	}
}

func TestRenderInventoryAndLastSync(t *testing.T) {
	di := &Diagnosis{
		Stacks: []StackInventory{
			{Name: "blog", Source: "me/blog@main", Domain: "blog.example.com", DeployRef: "main@abc123"},
			{Name: "nc", Source: "path:apps/nc", Domain: "nc.example.com", AutoDeploy: true,
				Secrets: []string{"nc/db → env:DB_PASS"}, Update: "./update.sh"},
		},
		Webhooks: []WebhookInventory{{Repo: "me/blog", State: "active"}, {Repo: "me/server", State: "active"}},
		LastSync: &maintenance.Report{
			Webhooks: maintenance.WebhookResult{Synced: 2, Created: 1},
		},
	}
	var sb strings.Builder
	di.RenderProblems(&sb)
	di.RenderDetails(&sb)
	out := sb.String()

	for _, want := range []string{
		"Inventory",
		"me/blog@main",
		"webhook: active", // blog's webhook nested in its block
		"path:apps/nc",
		"secret: nc/db → env:DB_PASS",
		"update: ./update.sh",
		"Server repo", // me/server has no stack, listed separately
		"me/server",
		"Last sync",
		"2 synced, 1 created",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q\n---\n%s", want, out)
		}
	}
}

func TestCaddyDNSWarning(t *testing.T) {
	dir := t.TempDir()
	store := secrets.NewStore(dir)
	cfg := &config.Config{Server: config.Server{TLS: &config.TLSConfig{DNS: "hetzner"}}}
	di := &Diagnosis{}
	di.checkCaddy(context.Background(), Deps{Config: cfg, Secrets: store, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	var out strings.Builder
	di.RenderProblems(&out)
	if !strings.Contains(out.String(), "DNS-01 is inactive") || !strings.Contains(out.String(), "herald/hetzner_token") {
		t.Fatalf("missing DNS warning: %s", out.String())
	}
}

func TestCheckRoutesDialsUpstream(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := closed.Addr().String()
	closed.Close()

	cfg := &config.Config{Routes: map[string]config.Route{
		"up":   {Domain: "up.example.com", Upstream: ln.Addr().String()},
		"down": {Domain: "down.example.com", Upstream: deadAddr},
	}}
	di := &Diagnosis{}
	di.checkRoutes(context.Background(), Deps{Config: cfg})

	got := map[string]Severity{}
	for _, c := range di.Checks {
		if c.Category != catRoutes {
			t.Errorf("category = %q", c.Category)
		}
		got[c.Label] = c.Severity
	}
	want := map[string]Severity{
		"down → " + deadAddr:         SeverityAttention,
		"up → " + ln.Addr().String(): SeverityOK,
	}
	if len(got) != 2 || got["down → "+deadAddr] != SeverityAttention || got["up → "+ln.Addr().String()] != SeverityOK {
		t.Errorf("checks = %v, want %v", got, want)
	}
}

// Linger is checked only when a quadlet stack exists, and fails with the
// enable-linger fix when loginctl does not report "yes".
func TestCheckLinger(t *testing.T) {
	// Quadlet stacks run in their own users' managers; only the Quadlet Caddy
	// runs in herald's and needs its linger.
	quadlet := &config.Config{Server: config.Server{Proxy: config.ProxyQuadlet}}
	compose := &config.Config{Stacks: map[string]config.Stack{"stalwart": {Path: "stacks/stalwart", Runtime: config.RuntimeQuadlet}}}
	cases := []struct {
		name   string
		cfg    *config.Config
		linger string
		want   []Severity
	}{
		{"docker caddy, no check", compose, "no", nil},
		{"linger on", quadlet, "yes", []Severity{SeverityOK}},
		{"linger off", quadlet, "no", []Severity{SeverityAttention}},
	}
	saved := portLimitFile
	t.Cleanup(func() { portLimitFile = saved })
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			script := "#!/bin/sh\necho " + tc.linger + "\n"
			if err := os.WriteFile(filepath.Join(bin, "loginctl"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			portLimitFile = filepath.Join(bin, "limit")
			if err := os.WriteFile(portLimitFile, []byte("80\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			di := &Diagnosis{}
			di.checkLinger(context.Background(), tc.cfg)
			var got []Severity
			for _, c := range di.Checks {
				got = append(got, c.Severity)
				if c.Severity == SeverityAttention && !strings.Contains(c.Fix, "loginctl enable-linger") {
					t.Errorf("fix = %q, want enable-linger", c.Fix)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("severities = %v, want %v", got, tc.want)
			}
		})
	}
}

// fakeBinDir writes each script into a fresh directory and makes it the whole
// PATH, so binaries not listed (docker) are absent, as on a Podman-only server.
func fakeBinDir(t *testing.T, scripts map[string]string) {
	t.Helper()
	bin := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}

func checkLabels(di *Diagnosis) []string {
	var out []string
	for _, c := range di.Checks {
		out = append(out, c.Label)
	}
	return out
}

// Docker is checked only for a server with compose stacks; a Podman-only
// server gets a Podman check and no Docker failure.
func TestCheckEnvironment_DockerOnlyForComposeStacks(t *testing.T) {
	quadlet := &config.Config{Stacks: map[string]config.Stack{"stalwart": {Path: "stacks/stalwart", Runtime: config.RuntimeQuadlet}}}
	compose := &config.Config{Stacks: map[string]config.Stack{"wiki": {Path: "stacks/wiki", Domain: "wiki.example.com"}}}
	deps := func(cfg *config.Config) Deps {
		dir := t.TempDir()
		return Deps{Config: cfg, DataDir: dir, Secrets: secrets.NewStore(dir)}
	}

	aardvark := filepath.Join(t.TempDir(), "aardvark-dns")
	if err := os.WriteFile(aardvark, nil, 0755); err != nil {
		t.Fatal(err)
	}
	saved := aardvarkPaths
	t.Cleanup(func() { aardvarkPaths = saved })
	aardvarkPaths = []string{aardvark}

	t.Run("quadlet only, no docker installed", func(t *testing.T) {
		fakeBinDir(t, map[string]string{"git": "echo git version 2.50.0", "podman": "echo 6.2.1"})
		di := &Diagnosis{}
		di.checkEnvironment(context.Background(), deps(quadlet))
		labels := checkLabels(di)
		if !slices.Contains(labels, "docker: not needed (no compose stacks)") {
			t.Errorf("labels = %q, want the docker-not-needed pass", labels)
		}
		if !slices.Contains(labels, "podman 6.2.1") || !slices.Contains(labels, "aardvark-dns") {
			t.Errorf("labels = %q, want a podman version and aardvark-dns", labels)
		}
		for _, c := range di.Checks {
			if c.Label == "docker" || c.Label == "compose" {
				t.Errorf("docker check ran: %+v", c)
			}
		}
	})

	t.Run("compose stack without docker fails", func(t *testing.T) {
		fakeBinDir(t, map[string]string{"git": "echo git version 2.50.0"})
		di := &Diagnosis{}
		di.checkEnvironment(context.Background(), deps(compose))
		var failed []string
		for _, c := range di.Checks {
			if c.Severity == SeverityAttention {
				failed = append(failed, c.Label)
			}
		}
		if !slices.Contains(failed, "docker") || !slices.Contains(failed, "compose") {
			t.Errorf("failed checks = %q, want docker and compose", failed)
		}
		if slices.ContainsFunc(checkLabels(di), func(l string) bool { return strings.HasPrefix(l, "podman") }) {
			t.Error("podman checked without a quadlet stack")
		}
	})

	// Podman starts containers without it and only warns; names such as
	// NetworkAlias= then do not resolve.
	t.Run("quadlet stack without aardvark-dns fails", func(t *testing.T) {
		fakeBinDir(t, map[string]string{"git": "echo git version 2.50.0", "podman": "echo 6.2.1"})
		aardvarkPaths = []string{filepath.Join(t.TempDir(), "missing")}
		defer func() { aardvarkPaths = []string{aardvark} }()
		di := &Diagnosis{}
		di.checkEnvironment(context.Background(), deps(quadlet))
		for _, c := range di.Checks {
			if c.Label == "aardvark-dns" && c.Severity == SeverityAttention {
				return
			}
		}
		t.Errorf("checks = %+v, want a failed aardvark-dns check", di.Checks)
	})

	t.Run("quadlet stack without podman fails", func(t *testing.T) {
		fakeBinDir(t, map[string]string{"git": "echo git version 2.50.0"})
		di := &Diagnosis{}
		di.checkEnvironment(context.Background(), deps(quadlet))
		for _, c := range di.Checks {
			if c.Label == "podman" && c.Severity == SeverityAttention && c.Fix == "install Podman" {
				return
			}
		}
		t.Errorf("checks = %+v, want a failed podman check", di.Checks)
	})
}

// A server whose stacks have no domain runs no Caddy, so doctor reports no
// Caddy checks at all; it would otherwise fail on a container that never exists.
func TestRun_NoCaddyChecksWithoutDomains(t *testing.T) {
	fakeBinDir(t, map[string]string{"git": "echo git version 2.50.0", "podman": "echo 6.2.1", "loginctl": "echo yes", "systemctl": "exit 0"})
	dir := t.TempDir()
	cfg := &config.Config{
		Server: config.Server{Name: "mail", ServicesDir: t.TempDir()},
		Stacks: map[string]config.Stack{"stalwart": {Path: "stacks/stalwart", Runtime: config.RuntimeQuadlet}},
	}
	di := Run(context.Background(), Deps{Config: cfg, DataDir: dir, Secrets: secrets.NewStore(dir), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, c := range di.Checks {
		if c.Category == catCaddy {
			t.Errorf("caddy check without any domain: %+v", c)
		}
	}
}

// status must tell what the last push did, not only what runs now.
func TestCheckStacks_FollowsTheRecord(t *testing.T) {
	fakeBinDir(t, map[string]string{
		"docker": `case "$*" in *herald-crashed*) ;; *) echo '{"State":"running"}' ;; esac`,
		"git":    `case "$*" in *ls-remote*behind*) printf 'fffffff1234\trefs/heads/main\n' ;; *ls-remote*) printf 'abc1234999\trefs/heads/main\n' ;; esac`,
	})
	app := func(name string) config.Stack {
		return config.Stack{Repo: "me/" + name, Branch: "main", Domain: name + ".example.com"}
	}
	cfg := &config.Config{
		Server:        config.Server{Name: "pi", ServicesDir: t.TempDir()},
		Stacks:        map[string]config.Stack{},
		InvalidStacks: map[string]error{"typo": errors.New("domain is required")},
	}
	now := time.Now()
	deployed := func(name string) *deployer.DeployedRecord {
		entry := app(name)
		return &deployer.DeployedRecord{Version: "main@abc1234", Entry: &entry}
	}
	for name, rec := range map[string]*deployer.Record{
		"fine":    {Approved: now, Deployed: deployed("fine")},
		"behind":  {Approved: now, Deployed: deployed("behind")},
		"blocked": {Approved: now, Deployed: deployed("blocked"), Attempt: &deployer.Attempt{Trigger: deployer.TriggerAppPush, Outcome: deployer.Blocked, Step: "Pull images", Message: "manifest unknown", Ended: now}},
		"undone":  {Approved: now, Deployed: deployed("undone"), Attempt: &deployer.Attempt{Trigger: deployer.TriggerServerPush, Outcome: deployer.Blocked, Step: "Check", Ended: now}},
		"cut":     {Approved: now, Deployed: deployed("cut"), Attempt: &deployer.Attempt{Step: "Compose up"}},
		"crashed": {Approved: now, Deployed: deployed("crashed")},
		"down":    {Deployed: deployed("down")},
		"new":     nil,
	} {
		cfg.Stacks[name] = app(name)
		if rec == nil {
			continue
		}
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(cfg.Server.ServicesDir, name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "record.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}

	di := &Diagnosis{}
	di.checkStacks(t.Context(), Deps{Config: cfg, DataDir: t.TempDir(), Secrets: secrets.NewStore(t.TempDir()), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	var got []string
	for _, c := range di.Problems() {
		got = append(got, c.Label)
		if c.Fix == "" {
			t.Errorf("%s names no fix", c.Label)
		}
	}
	want := []string{"typo: blocked", "behind: behind main", "blocked: blocked at Pull images", "crashed: stopped", "cut: failed at Compose up", "new: needs deploy"}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q\nwant %q", got, want)
	}
	if !di.NeedsAction() {
		t.Error("nothing needs action")
	}
}

func TestCheckPortLimit(t *testing.T) {
	saved := portLimitFile
	t.Cleanup(func() { portLimitFile = saved })
	portLimitFile = filepath.Join(t.TempDir(), "limit")
	for limit, bad := range map[string]bool{"1024\n": true, "80\n": false, "25\n": false} {
		if err := os.WriteFile(portLimitFile, []byte(limit), 0o644); err != nil {
			t.Fatal(err)
		}
		di := &Diagnosis{}
		di.checkPortLimit()
		if di.NeedsAction() != bad {
			t.Errorf("limit %q: needs action = %v", limit, di.NeedsAction())
		}
	}
}

// Caddy keeps the certificate of a domain that left the config. It expires, and
// nobody has to do anything about it.
func TestCheckCertificates_OnlyServedDomains(t *testing.T) {
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app.example.com", "extra.example.com", "removed.example.com", "down.example.com"} {
		cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{name}, NotAfter: time.Now().Add(-time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		if err := tw.WriteHeader(&tar.Header{Name: name + ".crt", Mode: 0600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	home := t.TempDir() // a Quadlet Caddy of the user who runs the tests must not answer
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	tarball := filepath.Join(t.TempDir(), "certs.tar")
	if err := os.WriteFile(tarball, archive.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeBinDir(t, map[string]string{"docker": `case "$1" in
cp) /bin/cat ` + tarball + ` ;;
ps) echo abc ;;
inspect) echo '[{"Config":{"Labels":{"caddy_1":"https://extra.example.com:443, other.example.com","caddy_1.reverse_proxy":"x"}}}]' ;;
esac`})
	services := t.TempDir()
	if err := os.MkdirAll(filepath.Join(services, "down"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(services, "down", "record.json"), []byte(`{"deployed":{"version":"x@1","at":"2026-01-01T00:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Server: config.Server{ServicesDir: services}, Stacks: map[string]config.Stack{
		"app": {Path: "app", Domain: "app.example.com"}, "down": {Path: "down", Domain: "down.example.com"}}}

	di := &Diagnosis{}
	di.checkCertificates(t.Context(), Deps{Config: cfg, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, "")

	want := []string{"certificate app.example.com: expired", "certificate extra.example.com: expired"}
	if got := checkLabels(di); !slices.Equal(got, want) {
		t.Errorf("checks = %q, want %q: %+v", got, want, di.Checks)
	}
}

func TestCheckCaddyNetwork(t *testing.T) {
	saved := hostAddrs
	t.Cleanup(func() { hostAddrs = saved })
	addrs := func(cidrs ...string) func() ([]net.Addr, error) {
		return func() ([]net.Addr, error) {
			var out []net.Addr
			for _, c := range cidrs {
				ip, n, err := net.ParseCIDR(c)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, &net.IPNet{IP: ip, Mask: n.Mask})
			}
			return out, nil
		}
	}
	const private = "fd00::1/64"
	for name, tt := range map[string]struct {
		docker string
		addrs  []string
		want   Severity
	}{
		"dual stack":                     {"echo true", []string{"2001:db8::1/64"}, SeverityOK},
		"IPv4 only, public IPv6 address": {"echo false", []string{"192.0.2.1/24", "2001:db8::1/64"}, SeverityWarning},
		"IPv4 only, no public IPv6":      {"echo false", []string{"192.0.2.1/24", "fe80::1/64", private, "::1/128"}, SeverityOK},
		"no network":                     {"exit 1", nil, SeverityAttention},
	} {
		t.Run(name, func(t *testing.T) {
			fakeBinDir(t, map[string]string{"docker": tt.docker})
			hostAddrs = addrs(tt.addrs...)
			di := &Diagnosis{}
			di.checkCaddyNetwork(t.Context())
			if len(di.Checks) != 1 || di.Checks[0].Severity != tt.want {
				t.Fatalf("checks = %+v, want one of severity %v", di.Checks, tt.want)
			}
			if tt.want == SeverityWarning && !strings.Contains(di.Checks[0].Fix, "migration.md#") {
				t.Errorf("fix %q does not name the migration steps", di.Checks[0].Fix)
			}
		})
	}
}
