// Package doctor runs the checks behind `herald status`: what is wrong on this
// server, and the command that fixes it.
//
// It gathers everything live, GitHub's token and webhooks included. It is
// read-only: it never pulls, deploys, creates the Caddy network, or generates
// secrets.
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
	"sync"
	"time"

	bootstrap "github.com/nogo/herald/internal/init"

	"github.com/nogo/herald/internal/caddy"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	githelper "github.com/nogo/herald/internal/git"
	"github.com/nogo/herald/internal/github"
	"github.com/nogo/herald/internal/maintenance"
	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/status"
	"github.com/nogo/herald/internal/systemd"
)

// Check categories.
const (
	catSystem   = "System"
	catRepo     = "Repo & config"
	catGitHub   = "GitHub"
	catWebhooks = "Webhooks"
	catCaddy    = "Caddy"
	catStacks   = "Stacks"
	catRoutes   = "Routes"
)

// categoryOrder is the display order: a stack that failed comes first.
var categoryOrder = []string{catStacks, catRepo, catRoutes, catCaddy, catSystem, catGitHub, catWebhooks}

// Severity orders checks from healthy to broken.
type Severity int

const (
	SeverityOK        Severity = iota // healthy
	SeverityAttention                 // broken; needs an admin action with a known fix
	SeverityWarning                   // suspicious but not necessarily wrong
)

// MarshalText names the severity in JSON.
func (s Severity) MarshalText() ([]byte, error) {
	return []byte([]string{"ok", "attention", "warning"}[s]), nil
}

// Check is a single diagnosis result. Label is a short name used both in the
// grouped healthy view and the problem list; Detail/Fix appear only for problems.
type Check struct {
	Category string   `json:"category"`
	Label    string   `json:"label"`
	Severity Severity `json:"severity"`
	Detail   string   `json:"detail,omitempty"`
	Fix      string   `json:"fix,omitempty"`
}

// StackInventory is the operational record for one stack (admin-only data).
type StackInventory struct {
	Name       string
	Source     string // "owner/repo@ref" or "path:<dir>"
	Domain     string
	DeployRef  string   // the last version that worked, or ""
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
	Checks   []Check
	Stacks   []StackInventory
	Webhooks []WebhookInventory
	LastSync *maintenance.Report
}

// Deps are the inputs doctor needs. Config may be nil when the config failed to
// load; ConfigErr then carries the reason and config-dependent checks are skipped.
type Deps struct {
	DataDir    string
	Config     *config.Config
	ConfigErr  error
	Secrets    *secrets.Store
	Token      string
	ServerRepo string
	HeraldPort int
	Logger     *slog.Logger
}

// Run executes every check and assembles the inventory. It never returns an error:
// each check records its own outcome so one failure does not abort the rest.
func Run(ctx context.Context, d Deps) *Diagnosis {
	di := &Diagnosis{}
	di.LastSync, _ = maintenance.LoadReport(d.DataDir)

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
	if last := di.LastSync; last != nil && last.ServerRepo.Error != "" {
		di.fail(catRepo, "server repo: the last pull failed, nothing was deployed", last.ServerRepo.Error,
			"repair the clone at "+repoDir+", then: sudo -iu herald herald sync")
	}

	if d.ConfigErr != nil {
		di.fail(catRepo, "config", d.ConfigErr.Error(), "fix config.yml in the server repo and push")
	} else {
		di.pass(catRepo, "config")
	}
}

func (di *Diagnosis) checkGitHub(ctx context.Context, d Deps) {
	usesGitHub := d.ServerRepo != ""
	if d.Config != nil {
		usesGitHub = len(d.Config.GitHubRepos(d.ServerRepo)) > 0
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
	for _, ws := range github.ListWebhookStatuses(ctx, d.Config, client, d.ServerRepo) {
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

// hostAddrs lists this server's addresses. Tests replace it.
var hostAddrs = net.InterfaceAddrs

// checkCaddyNetwork warns when IPv6 clients would all look like one: Herald gives
// a new network IPv6, but leaves one from before 6.0 as it is, because replacing it
// disconnects every app.
func (di *Diagnosis) checkCaddyNetwork(ctx context.Context) {
	exists, ipv6 := caddy.Network(ctx)
	switch {
	case !exists:
		di.fail(catCaddy, "network", "docker network 'caddy' does not exist", "herald caddy start creates it")
	case !ipv6 && hasPublicIPv6():
		di.warn(catCaddy, "network without IPv6",
			"this server has a public IPv6 address, but the caddy network has none: apps see every IPv6 visitor with the gateway's address",
			"replace the network: https://github.com/nogo/herald/blob/main/docs/migration.md#give-the-caddy-network-ipv6")
	default:
		di.pass(catCaddy, "network")
	}
}

func hasPublicIPv6() bool {
	addrs, _ := hostAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() == nil && n.IP.IsGlobalUnicast() && !n.IP.IsPrivate() {
			return true
		}
	}
	return false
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
		di.checkCaddyNetwork(ctx)
	}

	// Both read out of the running container, so they are meaningless when it is down.
	if running {
		hint := acmeLogHint(mgr)
		di.checkCertificates(ctx, d, hint)
		di.checkRenewals(ctx, hint)
	}
}

// deployedStackCount counts the stacks that were deployed and so should already
// have a certificate.
func deployedStackCount(d Deps) int {
	if d.Config == nil {
		return 0
	}
	n := 0
	for name := range d.Config.Stacks {
		if rec, err := deployer.StackInstance(d.Config, name).Record(); err == nil && rec.Deployed != nil {
			n++
		}
	}
	return n
}

// servedHosts lists every host name this server is meant to serve. Caddy keeps the
// certificate of a removed domain and lets it expire, which is no problem. Nil
// means unknown.
func servedHosts(ctx context.Context, d Deps) map[string]bool {
	if d.Config == nil {
		return nil
	}
	cfg := d.Config
	hosts := map[string]bool{strings.ToLower(cfg.Server.DeployDomain): true}
	if cfg.Server.TLS != nil {
		hosts[strings.ToLower(cfg.Server.TLS.Wildcard)] = true
	}
	for _, route := range cfg.Routes {
		hosts[strings.ToLower(route.Domain)] = true
	}
	for name, stack := range cfg.Stacks {
		// Nothing renews the certificate of a stack that is down on purpose.
		if rec, err := deployer.StackInstance(cfg, name).Record(); err == nil && rec.Stopped() {
			continue
		}
		hosts[strings.ToLower(stack.Domain)] = true
	}
	if !cfg.Server.ProxyIsQuadlet() {
		labelled, err := caddy.LabelledHosts(ctx)
		if err != nil {
			d.Logger.Warn("could not read the containers' caddy labels; checking every certificate", "error", err)
			return nil
		}
		for _, h := range labelled {
			hosts[h] = true
		}
	}
	return hosts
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

	if hosts := servedHosts(ctx, d); hosts != nil {
		certs = slices.DeleteFunc(certs, func(c caddy.CertInfo) bool {
			return !slices.ContainsFunc(c.Domains, func(name string) bool { return hosts[strings.ToLower(name)] })
		})
		if len(certs) == 0 {
			return
		}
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
	for _, name := range slices.Sorted(maps.Keys(d.Config.InvalidRoutes)) {
		di.fail(catRoutes, name+": blocked", d.Config.InvalidRoutes[name].Error(), "fix the route in config.yml and push")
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
	for _, name := range slices.Sorted(maps.Keys(d.Config.InvalidStacks)) {
		di.fail(catStacks, name+": blocked", d.Config.InvalidStacks[name].Error(), "fix its entry in config.yml and push")
	}
	heads := remoteHeads(ctx, d)
	for _, name := range slices.Sorted(maps.Keys(d.Config.Stacks)) {
		di.checkStack(ctx, d, name, heads[name])
	}
}

// checkStack reports one stack: first how its last deploy ended, then whether it
// waits for a person, then what the runtime says.
func (di *Diagnosis) checkStack(ctx context.Context, d Deps, name, remoteHead string) {
	stack, inst := d.Config.Stacks[name], deployer.StackInstance(d.Config, name)
	deploy := deployer.DeployCommand(name)
	rec, err := inst.Record()
	if err != nil {
		di.fail(catStacks, name+": record not readable", err.Error(), "")
		return
	}
	if rec.Stopped() {
		di.pass(catStacks, name+" (stopped with herald down)")
		return
	}

	if missing, err := d.Secrets.MissingRequired(stack.Secrets); err != nil {
		di.warn(catStacks, name+": secrets", "could not check: "+err.Error(), "")
	} else if len(missing) > 0 {
		di.fail(catStacks, name+": missing required secret",
			strings.Join(missing, ", "), "sudo herald secret set "+missing[0])
	}
	if inst.Deploying() {
		di.pass(catStacks, name+" (deploying)")
		return
	}

	_, invalid := d.Config.InvalidStacks[name]
	// An error counts as changed, which is what the next sync makes of it.
	compared, _ := deployer.Compare(ctx, config.DataDir(d.DataDir).Repo(), stack, rec)
	switch last := rec.Attempt; {
	case last != nil && last.Ended.IsZero():
		di.fail(catStacks, name+": failed at "+last.Step, "Herald stopped during this step", deploy)
	case rec.Pending(stack, compared):
		label := name + ": " + string(last.Outcome)
		if last.Step != "" {
			label += " at " + last.Step
		}
		di.fail(catStacks, label, fmt.Sprintf("%s, %s: %s", last.Trigger, last.Ended.Local().Format("2006-01-02 15:04"), last.Message), deploy)
	case invalid: // reported above; the entry here is the one it runs with
	default:
		di.checkUpToDate(d, name, rec, compared, remoteHead)
	}
	if rec.Deployed != nil || rec.Attempt != nil {
		di.checkState(ctx, stack, inst, name)
	}
}

// checkUpToDate reports a stack that waits for a person, and one whose push never
// arrived: GitHub does not repeat a webhook that found no daemon.
func (di *Diagnosis) checkUpToDate(d Deps, name string, rec *deployer.Record, compared deployer.Comparison, remoteHead string) {
	stack, deploy := d.Config.Stacks[name], deployer.DeployCommand(name)
	switch {
	case compared == deployer.New:
		di.fail(catStacks, name+": needs deploy", "a first deploy is manual", deploy)
		return
	case compared == deployer.Changed && stack.AutoDeploy:
		di.fail(catStacks, name+": needs deploy", "it changed since its last deploy, and no sync has deployed it yet", "sudo -iu herald herald sync")
		return
	case compared == deployer.Changed:
		di.fail(catStacks, name+": needs deploy", "it changed since its last deploy, and auto_deploy is off", deploy)
		return
	}
	_, commit, ok := strings.Cut(rec.Deployed.Version, "@")
	if ok && commit != "" && remoteHead != "" && !strings.HasPrefix(remoteHead, commit) {
		di.fail(catStacks, name+": behind "+stack.Branch,
			fmt.Sprintf("GitHub has %.7s, deployed is %s; the push did not arrive here", remoteHead, commit), deploy)
	}
}

// remoteHeads asks GitHub for the head of each branch that a stack follows. A
// stack with a tag or a tag_pattern does not deploy its branch, so its head says
// nothing. Best-effort: checkGitHub reports a GitHub that does not answer.
func remoteHeads(ctx context.Context, d Deps) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	heads := map[string]string{}
	var mu sync.Mutex // guards heads
	var wg sync.WaitGroup
	for name, stack := range d.Config.Stacks {
		if stack.Repo == "" || stack.Branch == "" || stack.TagPattern != "" {
			continue
		}
		wg.Go(func() {
			head, err := githelper.RemoteHead(ctx, d.Token, githelper.RepoURL(stack.Repo), stack.Branch)
			if err != nil {
				d.Logger.Warn("could not read the branch from GitHub", "stack", name, "error", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			heads[name] = head
		})
	}
	wg.Wait()
	return heads
}

func (di *Diagnosis) checkState(ctx context.Context, stack config.Stack, inst deployer.Instance, name string) {
	inspect := deployer.InspectCommand(stack, name)
	switch up, total, state, _ := status.StackState(ctx, stack, inst, name); state {
	case "running":
		di.pass(catStacks, name)
	case "degraded":
		di.fail(catStacks, name+": degraded", fmt.Sprintf("%d of %d running", up, total), inspect)
	case "stopped":
		di.fail(catStacks, name+": stopped", "it was deployed and nothing of it runs", inspect)
	default:
		di.warn(catStacks, name+": state unknown", "could not ask its runtime", inspect)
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
	di.checkPortLimit()
}

// portLimitFile holds the lowest port that a user other than root may bind. Tests
// replace it.
var portLimitFile = "/proc/sys/net/ipv4/ip_unprivileged_port_start"

// checkPortLimit verifies that the rootless Caddy can bind port 80.
func (di *Diagnosis) checkPortLimit() {
	data, err := os.ReadFile(portLimitFile)
	if err != nil {
		return
	}
	if limit, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && limit > 80 {
		di.fail(catSystem, "ports 80 and 443", fmt.Sprintf("the Quadlet Caddy cannot bind them: users may bind ports from %d only", limit),
			"run scripts/install.sh again, which sets net.ipv4.ip_unprivileged_port_start=80")
	}
}

func (di *Diagnosis) checkOrphans(ctx context.Context, d Deps) {
	if d.Config == nil {
		return
	}
	for _, o := range deployer.Orphans(ctx, d.Config) {
		di.warn(catStacks, o.Name+": orphan", "on this server as a "+o.Runtime+" stack, but not in config.yml",
			"remove it: sudo -iu herald herald down "+o.Name)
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
		if rec, err := deployer.StackInstance(d.Config, name).Record(); err == nil && rec.Deployed != nil {
			inv.DeployRef = rec.Deployed.Version
		}
		for _, s := range stack.Secrets {
			inv.Secrets = append(inv.Secrets, s.Key+" → "+s.Type+":"+s.Target)
		}
		di.Stacks = append(di.Stacks, inv)
	}
}
