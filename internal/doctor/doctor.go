// Package doctor runs Herald's operator-facing diagnosis. It answers one question
// — "why is this server not deploying itself correctly?" — with actionable output
// grouped by category, plus the operational inventory that the public status page
// must not expose.
//
// Unlike the maintenance pass, doctor gathers everything live (including live
// GitHub token/webhook verification). It is run rarely and deliberately, so the
// cost of live checks is acceptable; it does not lean on last-sync.json for
// freshness. It is read-only: it never pulls, deploys, creates the Caddy network,
// or generates secrets.
package doctor

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	bootstrap "github.com/nogo/herald/internal/init"

	"github.com/nogo/herald/internal/caddy"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	githelper "github.com/nogo/herald/internal/git"
	"github.com/nogo/herald/internal/github"
	"github.com/nogo/herald/internal/helper"
	"github.com/nogo/herald/internal/maintenance"
	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/status"
	"github.com/nogo/herald/internal/systemd"
)

// Check categories, in display order.
const (
	catSystem   = "System"
	catRepo     = "Repo & config"
	catGitHub   = "GitHub"
	catWebhooks = "Webhooks"
	catCaddy    = "Caddy"
	catStacks   = "Stacks"
	catRoutes   = "Routes"
)

var categoryOrder = []string{catSystem, catRepo, catGitHub, catWebhooks, catCaddy, catRoutes, catStacks}

// Severity orders checks from healthy to broken.
type Severity int

const (
	SeverityOK        Severity = iota // healthy
	SeverityAttention                 // broken; needs an admin action with a known fix
	SeverityWarning                   // suspicious but not necessarily wrong
)

// Check is a single diagnosis result. Label is a short name used both in the
// grouped healthy view and the problem list; Detail/Fix appear only for problems.
type Check struct {
	Category string
	Label    string
	Severity Severity
	Detail   string
	Fix      string
}

// StackInventory is the operational record for one stack (admin-only data).
type StackInventory struct {
	Name       string
	Source     string // "owner/repo@ref" or "path:<dir>"
	Domain     string
	DeployRef  string   // raw deployed_ref stamp, or "" if never deployed
	Secrets    []string // "key → type:target" (names only, never values)
	AutoDeploy bool
	Update     string
}

// WebhookInventory is the live webhook state for one repo.
type WebhookInventory struct {
	Repo  string
	State string // "active", "inactive", "missing", or "error: ..."
}

// Diagnosis is the full doctor result: checks plus operational inventory.
type Diagnosis struct {
	Server    string
	StatusURL string // public status page URL, or "" if no deploy domain
	Checks    []Check
	Stacks    []StackInventory
	Webhooks  []WebhookInventory
	LastPass  *maintenance.Report
}

// Deps are the inputs doctor needs. Config may be nil when the config failed to
// load; ConfigErr then carries the reason and config-dependent checks are skipped.
type Deps struct {
	DataDir    string
	Config     *config.Config
	ConfigErr  error
	Secrets    *secrets.Store
	Token      string
	IaCRepo    string
	HeraldPort int
	Logger     *slog.Logger
}

// Run executes every check and assembles the inventory. It never returns an error:
// each check records its own outcome so one failure does not abort the rest.
func Run(ctx context.Context, d Deps) *Diagnosis {
	di := &Diagnosis{}
	if d.Config != nil {
		di.Server = d.Config.Server.Name
	}

	di.checkEnvironment(ctx, d)
	di.checkConfigAndRepo(ctx, d)
	di.checkGitHub(ctx, d)
	if d.Config == nil || d.Config.NeedsProxy() {
		di.checkCaddy(ctx, d)
	}
	di.checkRoutes(ctx, d)
	di.checkStacks(ctx, d)
	di.checkOrphans(ctx, d)

	di.buildInventory(d)
	di.LastPass, _ = maintenance.LoadReport(d.DataDir)
	return di
}

func (di *Diagnosis) pass(category, label string) {
	di.Checks = append(di.Checks, Check{Category: category, Label: label, Severity: SeverityOK})
}

func (di *Diagnosis) fail(category, label, detail, fix string) {
	di.Checks = append(di.Checks, Check{Category: category, Label: label, Severity: SeverityAttention, Detail: detail, Fix: fix})
}

func (di *Diagnosis) warn(category, label, detail, fix string) {
	di.Checks = append(di.Checks, Check{Category: category, Label: label, Severity: SeverityWarning, Detail: detail, Fix: fix})
}

func (di *Diagnosis) checkEnvironment(ctx context.Context, d Deps) {
	// Docker is needed only for compose stacks (and the caddy-docker-proxy that
	// routes them). Without config, assume it is, as earlier versions did.
	if d.Config == nil || d.Config.NeedsDocker() {
		if v, err := bootstrap.CheckDocker(ctx); err != nil {
			di.fail(catSystem, "docker", "docker info failed",
				"install Docker and ensure your user is in the 'docker' group")
		} else {
			// CheckDocker returns "Docker 29.5.2"; trim the redundant prefix.
			di.pass(catSystem, "docker "+strings.TrimPrefix(v, "Docker "))
		}

		if v, err := bootstrap.CheckDockerCompose(ctx); err != nil {
			di.fail(catSystem, "compose", "plugin not found", "install the Docker Compose plugin")
		} else {
			di.pass(catSystem, "compose "+v)
		}
	} else {
		di.pass(catSystem, "docker: not needed (no compose stacks)")
	}

	if d.Config != nil && hasQuadletStacks(d.Config) {
		if v, err := checkPodman(ctx); err != nil {
			di.fail(catSystem, "podman", "podman not found", "install Podman")
		} else {
			di.pass(catSystem, "podman "+v)
		}
		if p := findAardvark(); p == "" {
			di.fail(catSystem, "aardvark-dns", "not installed: Quadlet containers cannot reach each other by name (NetworkAlias=, container names)",
				"install aardvark-dns (Debian: apt install aardvark-dns)")
		} else {
			di.pass(catSystem, "aardvark-dns")
		}
	}

	if v, err := bootstrap.CheckGit(ctx); err != nil {
		di.fail(catSystem, "git", "git not found", "install git")
	} else {
		di.pass(catSystem, "git "+v)
	}

	if err := bootstrap.CheckDataDir(d.DataDir); err != nil {
		di.fail(catSystem, "data dir", err.Error(), "")
	} else {
		di.pass(catSystem, "data dir")
	}

	switch err := d.Secrets.HealthCheck(); {
	case err != nil && d.Secrets.IsRemote():
		di.fail(catSystem, "secrets store", err.Error(),
			"sudo systemctl status herald-helper.socket herald-helper.service; sudo journalctl -u herald-helper")
	case err != nil:
		di.fail(catSystem, "secrets store", err.Error(),
			"run herald init to create the age key, or restore the key that encrypted secrets.age")
	case d.Secrets.IsRemote():
		di.pass(catSystem, "secrets store (held by root helper)")
	default:
		// Without the helper the herald user holds every stack's secrets, so
		// one compromised container or daemon reads them all.
		di.warn(catSystem, "secrets held by the herald user",
			"every stack's secrets are readable by herald and anything that runs as herald",
			"rerun scripts/install.sh to set up the helper, then: sudo herald helper migrate")
	}

	// A sealed key protects nothing while the plaintext copy still sits next
	// to it: backups and disk images keep carrying the key in clear text.
	if plaintext, sealed := d.Secrets.KeyState(); plaintext && sealed {
		di.warn(catSystem, "plaintext age.key still present",
			"the key is sealed in "+d.Secrets.SealedKeyPath()+", but the plaintext copy remains",
			"back it up offline, then shred -u "+d.Secrets.KeyPath())
	}
}

func (di *Diagnosis) checkConfigAndRepo(ctx context.Context, d Deps) {
	if bootstrap.NothingPushed(ctx, d.DataDir) {
		di.pass(catRepo, "nothing pushed yet; on your laptop: "+strings.Join(bootstrap.LocalRemoteCommands(d.DataDir), " or "))
		return
	}
	repoDir := config.DataDir(d.DataDir).Repo()
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		di.fail(catRepo, "server repo", "no git clone at "+repoDir, "herald init <server-repo>")
	} else if err := githelper.CmdWithAuth(ctx, d.Token, repoDir, "ls-remote", "--quiet", "origin", "HEAD").Run(); err != nil {
		di.warn(catRepo, "server repo", "git ls-remote failed: "+err.Error(),
			"check network and credentials for the server repo")
	} else {
		di.pass(catRepo, "server repo")
	}

	if d.ConfigErr != nil {
		di.fail(catRepo, "config", d.ConfigErr.Error(), "fix config.yml in the server repo and push")
	} else {
		di.pass(catRepo, "config")
	}
}

func (di *Diagnosis) checkGitHub(ctx context.Context, d Deps) {
	usesGitHub := d.IaCRepo != ""
	if d.Config != nil {
		usesGitHub = len(d.Config.GitHubRepos(d.IaCRepo)) > 0
	}
	if !usesGitHub {
		return
	}
	if d.Token == "" {
		di.fail(catGitHub, "token", "no token in config or secrets store", "herald auth login")
		return
	}
	if login, err := github.GetUser(ctx, d.Token); err != nil {
		di.fail(catGitHub, "token", err.Error(), "herald auth login")
	} else {
		di.pass(catGitHub, "token ("+login+")")
	}

	if _, err := d.Secrets.Get("herald/webhook_secret"); err != nil {
		di.fail(catGitHub, "webhook secret", "missing from secrets store", "herald webhooks sync regenerates it")
	} else {
		di.pass(catGitHub, "webhook secret")
	}

	// Live webhook verification, reused to fill the webhook inventory in one pass.
	if d.Config == nil {
		return
	}
	client := github.NewGitHubClient(d.Token, d.Logger)
	for _, ws := range github.ListWebhookStatuses(ctx, d.Config, client, d.IaCRepo) {
		inv := WebhookInventory{Repo: ws.Repo}
		switch {
		case ws.Error != nil:
			inv.State = "error: " + ws.Error.Error()
			di.warn(catWebhooks, ws.Repo, ws.Error.Error(), "")
		case !ws.Found:
			inv.State = "missing"
			di.fail(catWebhooks, ws.Repo, "no Herald webhook registered on GitHub", "herald webhooks sync")
		case !ws.Active:
			inv.State = "inactive"
			di.warn(catWebhooks, ws.Repo, "webhook present but inactive", "herald webhooks sync")
		default:
			inv.State = "active"
			di.pass(catWebhooks, ws.Repo)
		}
		di.Webhooks = append(di.Webhooks, inv)
	}
}

func hasQuadletStacks(cfg *config.Config) bool {
	for _, stack := range cfg.Stacks {
		if stack.IsQuadlet() {
			return true
		}
	}
	return false
}

// aardvarkPaths are where Podman looks for aardvark-dns, its resolver for
// container names on a network (helper_binaries_dir's defaults). Without it
// Podman only warns and starts the containers with DNS off.
var aardvarkPaths = []string{
	"/usr/local/libexec/podman/aardvark-dns",
	"/usr/local/lib/podman/aardvark-dns",
	"/usr/libexec/podman/aardvark-dns",
	"/usr/lib/podman/aardvark-dns",
}

func findAardvark() string {
	for _, p := range aardvarkPaths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// checkPodman returns the Podman client version. The CLI runs it directly;
// doctor is not part of herald.service's sandbox.
func checkPodman(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "podman", "version", "--format", "{{.Client.Version}}").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// acmeLogHint is the one command that explains any certificate problem here:
// Docker's container log, or the journal of the rootless Quadlet unit.
func acmeLogHint(mgr *caddy.CaddyManager) string {
	if mgr.UsesDocker() {
		return "docker logs herald-caddy 2>&1 | grep -iE 'challenge|caa|renew'"
	}
	return "journalctl --user -u herald-caddy | grep -iE 'challenge|caa|renew'"
}

func (di *Diagnosis) checkCaddy(ctx context.Context, d Deps) {
	mgr := &caddy.CaddyManager{Config: d.Config, Logger: d.Logger, HeraldPort: d.HeraldPort, Secrets: d.Secrets}
	if warning := mgr.DNSWarning(); warning != "" {
		di.warn(catCaddy, "DNS-01", warning, "herald secret set "+caddy.HetznerTokenKey)
	}
	running, err := mgr.IsRunning(ctx)
	switch {
	case err != nil:
		di.warn(catCaddy, "running", "could not query herald-caddy: "+err.Error(), "")
	case !running:
		di.fail(catCaddy, "running", "herald-caddy is not running",
			"herald caddy start (or restart herald.service)")
	default:
		di.pass(catCaddy, "running")
	}

	// The caddy network carries compose stacks to Caddy; Quadlet Caddy runs on
	// the host network and has none.
	if mgr.UsesDocker() {
		if !caddy.NetworkExists(ctx) {
			di.fail(catCaddy, "network", "docker network 'caddy' does not exist", "herald caddy start creates it")
		} else {
			di.pass(catCaddy, "network")
		}
	}

	// Both read out of the running container, so they are meaningless when it is down.
	if running {
		hint := acmeLogHint(mgr)
		di.checkCertificates(ctx, d, hint)
		di.checkRenewals(ctx, hint)
	}
}

// deployedStackCount counts stacks with a deploy directory, i.e. stacks that
// should already have a certificate.
func deployedStackCount(d Deps) int {
	if d.Config == nil {
		return 0
	}
	n := 0
	for name := range d.Config.Stacks {
		if deployer.StackInstance(d.Config, name).Exists() {
			n++
		}
	}
	return n
}

// checkCertificates reports certificates that are expired or too close to expiry
// to still be renewing normally. A running Caddy serving a dead certificate is
// otherwise indistinguishable from a healthy one.
func (di *Diagnosis) checkCertificates(ctx context.Context, d Deps, acmeLogHint string) {
	certs, err := caddy.ListCertificates(ctx)
	if err != nil {
		di.warn(catCaddy, "certificates", "could not read Caddy's certificate store: "+err.Error(), "")
		return
	}
	if len(certs) == 0 {
		// An empty store with stacks already deployed is the signature of a
		// recreated caddy_data volume: new ACME account, and every certificate
		// about to be re-issued at once against the weekly per-domain limit.
		if n := deployedStackCount(d); n > 0 {
			di.warn(catCaddy, "certificates",
				fmt.Sprintf("no certificates stored, but %d stack(s) are deployed — the caddy_data volume looks recreated", n),
				"expect re-issuance; watch for Let's Encrypt rate limits: "+acmeLogHint)
		}
		return
	}

	soonest := certs[0]
	problems := 0
	for _, c := range certs {
		if c.NotAfter.Before(soonest.NotAfter) {
			soonest = c
		}
		switch {
		case c.Expired():
			problems++
			di.fail(catCaddy, "certificate "+c.Name()+": expired",
				fmt.Sprintf("expired %s ago (issuer %s)", humanDays(-c.Remaining()), c.Issuer),
				acmeLogHint)
		case c.Remaining() < caddy.ExpiryThreshold:
			problems++
			di.fail(catCaddy, "certificate "+c.Name()+": renewal overdue",
				fmt.Sprintf("expires in %s; Caddy renews at 30 days, so renewal is failing", humanDays(c.Remaining())),
				acmeLogHint)
		}
	}
	if problems == 0 {
		di.pass(catCaddy, fmt.Sprintf("certificates (%d, next expiry %s)", len(certs), humanDays(soonest.Remaining())))
	}
}

// checkRenewals surfaces the newest ACME failure from Caddy's log. This catches a
// broken renewal weeks before checkCertificates can — the certificate is still
// valid while the renewals behind it are already failing.
func (di *Diagnosis) checkRenewals(ctx context.Context, acmeLogHint string) {
	rerr, err := caddy.RecentRenewalError(ctx, caddy.RenewalErrorWindow)
	if err != nil {
		di.warn(catCaddy, "renewals", "could not read Caddy logs: "+err.Error(), "")
		return
	}
	if rerr == nil {
		di.pass(catCaddy, "renewals")
		return
	}
	label := "renewal failing"
	if rerr.Identifier != "" {
		label = "renewal failing: " + rerr.Identifier
	}
	di.fail(catCaddy, label,
		fmt.Sprintf("%s (last attempt %s)", rerr.Detail, rerr.At.Local().Format(time.RFC3339)),
		acmeLogHint)
}

// humanDays renders a duration at the granularity operators think in.
func humanDays(d time.Duration) string {
	if d < 24*time.Hour {
		return fmt.Sprintf("%d hours", int(d.Hours()))
	}
	if days := int(d.Hours() / 24); days != 1 {
		return fmt.Sprintf("%d days", days)
	}
	return "1 day"
}

// routeDialTimeout bounds the TCP connection to a route upstream.
const routeDialTimeout = 3 * time.Second

// checkRoutes dials each route upstream. A route deploys nothing, so an
// accepted TCP connection is the only health signal herald has for it.
func (di *Diagnosis) checkRoutes(ctx context.Context, d Deps) {
	if d.Config == nil {
		return
	}
	dialer := net.Dialer{Timeout: routeDialTimeout}
	for _, name := range slices.Sorted(maps.Keys(d.Config.Routes)) {
		route := d.Config.Routes[name]
		label := name + " → " + route.Upstream
		conn, err := dialer.DialContext(ctx, "tcp", route.Upstream)
		if err != nil {
			di.fail(catRoutes, label, "upstream does not accept a TCP connection: "+err.Error(),
				"check that the service runs on "+route.Upstream+" and that the firewall allows this server")
			continue
		}
		conn.Close()
		di.pass(catRoutes, label)
	}
}

func (di *Diagnosis) checkStacks(ctx context.Context, d Deps) {
	if d.Config == nil {
		return
	}
	di.checkLinger(ctx, d.Config)
	for _, name := range slices.Sorted(maps.Keys(d.Config.Stacks)) {
		stack := d.Config.Stacks[name]

		// Required secrets — checked even when undeployed, so a stack blocked on
		// secrets surfaces its fix before first deploy.
		if missing, err := d.Secrets.MissingRequired(stack.Secrets); err != nil {
			di.warn(catStacks, name+": secrets", "could not check: "+err.Error(), "")
		} else if len(missing) > 0 {
			di.fail(catStacks, name+": missing required secret",
				strings.Join(missing, ", "), "herald secret set "+missing[0])
		}

		inst := deployer.StackInstance(d.Config, name)
		if !inst.Exists() {
			di.fail(catStacks, name+": not deployed",
				"no deploy directory — first deploy is manual", "herald deploy "+name)
			continue
		}
		// config.yml edited since the last deploy. A domain change is the case that
		// matters: the container keeps its old caddy label until it is redeployed,
		// so the new domain never gets a certificate.
		if inst.ConfigDrifted(stack) {
			di.fail(catStacks, name+": config drift",
				"config.yml changed this stack since its last deploy", "herald deploy "+name)
		}

		inspect, what := "docker compose -p "+inst.Project+" ps", "containers"
		switch {
		case stack.IsQuadlet():
			what = "services"
			services, _ := deployer.QuadletServices(name)
			inspect = "systemctl status " + strings.Join(services, " ")
		case stack.IsNative():
			what = "services"
			inspect = "systemctl status " + helper.NativeService(name) + "; journalctl -u " + helper.NativeService(name)
		}
		switch up, total, state, _ := status.StackState(ctx, stack, inst, name); state {
		case "running":
			di.pass(catStacks, name)
		case "degraded":
			di.warn(catStacks, name+": degraded",
				fmt.Sprintf("%d of %d %s running", up, total, what), inspect)
		case "stopped":
			di.warn(catStacks, name+": stopped",
				"deploy directory exists but no "+what+" are running", inspect)
		default:
			di.warn(catStacks, name+": state unknown",
				"could not read the stack's "+what, inspect)
		}
	}
}

// checkLinger verifies that the herald user's systemd manager outlives login
// sessions. The Quadlet Caddy runs in that manager: without linger it never
// starts at boot and stops when the last session of the user ends. Quadlet
// stacks run in their own users' managers, which the helper lingers.
func (di *Diagnosis) checkLinger(ctx context.Context, cfg *config.Config) {
	if !cfg.Server.ProxyIsQuadlet() {
		return
	}
	name := strconv.Itoa(os.Getuid())
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	out, err := systemd.UserCommand(ctx, "loginctl", "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value").Output()
	if err != nil || strings.TrimSpace(string(out)) != "yes" {
		di.fail(catSystem, "linger", "the Quadlet Caddy needs the "+name+" user's systemd manager to run without a login",
			"sudo loginctl enable-linger "+name)
		return
	}
	di.pass(catSystem, "linger")
}

func (di *Diagnosis) checkOrphans(ctx context.Context, d Deps) {
	if d.Config == nil {
		return
	}
	for _, project := range maintenance.DetectOrphans(ctx, d.Config) {
		name, _ := deployer.StackNameOf(project)
		di.warn(catStacks, project+": orphan", "running but not present in config",
			"inspect: docker compose -p "+project+" ps  ·  remove: herald down "+name)
	}
}

func (di *Diagnosis) buildInventory(d Deps) {
	if d.Config == nil {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(d.Config.Stacks)) {
		stack := d.Config.Stacks[name]
		inv := StackInventory{Name: name, Domain: stack.Domain}
		if stack.Repo != "" {
			ref := stack.Branch
			if stack.Tag != "" {
				ref = "tag:" + stack.Tag
			} else if stack.TagPattern != "" {
				ref = "tag:" + stack.TagPattern
			}
			inv.Source = stack.Repo + "@" + ref
		} else {
			inv.Source = "path:" + stack.Path
			inv.AutoDeploy = stack.AutoDeploy
			inv.Update = stack.UpdateScript
		}
		inv.DeployRef = deployer.StackInstance(d.Config, name).DeployedRef()
		for _, s := range stack.Secrets {
			inv.Secrets = append(inv.Secrets, s.Key+" → "+s.Type+":"+s.Target)
		}
		di.Stacks = append(di.Stacks, inv)
	}
}
