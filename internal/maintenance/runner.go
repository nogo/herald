// Package maintenance runs a sync: pull the server repo, read config.yml, ensure
// Caddy, reconcile the webhooks, compare every stack with its record and hand
// the new and the changed ones to the deployer. A server push, a daemon start
// and `herald sync` all run this one, so they cannot drift apart. It does not
// depend on Cobra or stdout.
package maintenance

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nogo/herald/internal/caddy"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	githelper "github.com/nogo/herald/internal/git"
	"github.com/nogo/herald/internal/github"
	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/status"
)

// Reconcile controls webhook reconciliation behavior for a pass.
type Reconcile int

const (
	ReconcileOff   Reconcile = iota // skip webhook sync
	ReconcileDelta                  // reconcile only when the desired repo set changed
	ReconcileFull                   // always reconcile (create, repair, prune)
)

// Options carry what differs between the triggers of a sync.
type Options struct {
	Trigger  deployer.Trigger
	Pull     bool      // pull the server repo before reading the config
	Webhooks Reconcile // webhook reconciliation mode
	// Answer posts the commit status even when the pull brought no new commit: a
	// deploy of this commit was interrupted, and its push still waits.
	Answer bool
}

// stackDeployer is what a sync needs of *deployer.Deployer, so that its handling
// of outcomes can be tested without a Docker host.
type stackDeployer interface {
	DeployAsync(req deployer.Request) (wait func(context.Context) deployer.Result)
}

// Runner performs syncs. Run is single-flight and ends only when its deploys
// have ended: an overlapping trigger (back-to-back server pushes) waits, so it
// cannot pull a new commit under a running deploy, and each push gets the result
// of the commit it brought.
type Runner struct {
	DataDir    string
	Logger     *slog.Logger
	Secrets    *secrets.Store
	Deployer   stackDeployer
	Config     *config.Live                   // authoritative config, published on reload
	Reload     func() (*config.Config, error) // read config.yml from disk
	IaCRepo    string                         // GitHub full name of the server repo, or ""
	HeraldPort int

	// PostCommitStatus reports the outcome of a sync that moved the server repo
	// to a new commit back to that commit (a GitHub commit status), so the
	// pusher sees it: once as pending when deploys start, once with their
	// result. Nil when the server repo is not on GitHub.
	PostCommitStatus func(ctx context.Context, sha, state, description string) error

	mu sync.Mutex
}

// Run executes one sync and returns a Report. It never returns an error: every
// step records its outcome in the Report, so a single failure does not abort the
// rest. Only what concerns the whole server stops every deploy: a failed pull, or
// a config.yml that cannot be used at all.
func (r *Runner) Run(ctx context.Context, opts Options) *Report {
	r.mu.Lock()
	defer r.mu.Unlock()

	rep := &Report{StartedAt: time.Now().UTC()}
	repoDir := config.DataDir(r.DataDir).Repo()
	defer func() {
		rep.FinishedAt = time.Now().UTC()
		if err := rep.Write(r.DataDir); err != nil {
			r.Logger.Warn("writing sync report", "error", err)
		}
		r.postCommitStatus(ctx, opts, rep, repoDir)
	}()

	rep.IaC.OldHEAD = gitHEAD(ctx, repoDir)
	if opts.Pull {
		r.pull(ctx, repoDir, rep)
	}
	rep.IaC.NewHEAD = gitHEAD(ctx, repoDir)

	cfg := r.Config.Load()
	if newCfg, err := r.Reload(); err != nil {
		rep.Config.Error = err.Error()
		r.Logger.Error("config.yml cannot be used; keeping the previous config, deploying nothing", "error", err)
		if errors.Is(err, os.ErrNotExist) {
			return rep
		}
	} else {
		cfg = newCfg
		r.publish(newCfg, rep)
	}

	// Ensure Caddy is running, protect its ACME account, survey TLS.
	rep.Caddy = r.ensureCaddy(ctx, cfg)
	rep.DNSWarning = (&caddy.CaddyManager{Config: cfg, Secrets: r.Secrets}).DNSWarning()
	if strings.HasPrefix(rep.Caddy, "running") || strings.HasPrefix(rep.Caddy, "started") {
		r.syncACMEAccount(ctx, rep)
		rep.Certificates = surveyCertificates(ctx)
	}

	r.reconcileWebhooks(ctx, cfg, opts, rep)

	rep.Orphans = deployer.Orphans(ctx, cfg)

	if rep.Config.Error == "" && rep.IaC.Error == "" {
		r.deployStacks(ctx, cfg, opts, rep, func() { r.postCommitStatus(ctx, opts, rep, repoDir) })
	}
	return rep
}

func (r *Runner) pull(ctx context.Context, repoDir string, rep *Report) {
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return
	}
	out, err := githelper.PullFFOnly(ctx, r.token(), repoDir)
	if err == nil {
		rep.IaC.Pulled = true
		return
	}
	rep.IaC.Error = strings.TrimSpace(out)
	if rep.IaC.Error == "" {
		rep.IaC.Error = err.Error()
	}
	r.Logger.Error("server repo not updated; deploying nothing", "error", rep.IaC.Error)
}

// publish makes cfg the config of the whole daemon and remembers its routes: a
// route deploys nothing and so has no record to fall back to when its entry
// breaks.
func (r *Runner) publish(cfg *config.Config, rep *Report) {
	r.Config.Store(cfg)
	rep.Config.Loaded = true
	for _, name := range slices.Sorted(maps.Keys(cfg.InvalidRoutes)) {
		rep.Config.InvalidRoutes = append(rep.Config.InvalidRoutes, cfg.InvalidRoutes[name].Error())
		r.Logger.Error("route blocked", "route", name, "error", cfg.InvalidRoutes[name])
	}
	if err := config.DataDir(r.DataDir).SaveRoutes(cfg.Routes); err != nil {
		rep.addErr("remembering the routes: %v", err)
	}
}

// postCommitStatus is best-effort: the sync already happened, and a GitHub
// outage must not turn into a failure of it. The report and log keep the
// outcome either way.
func (r *Runner) postCommitStatus(ctx context.Context, opts Options, rep *Report, repoDir string) {
	moved := rep.IaC.NewHEAD != rep.IaC.OldHEAD || opts.Answer
	if r.PostCommitStatus == nil || rep.IaC.NewHEAD == "" || !moved {
		return
	}
	rc := rep.Receipt(repoDir)
	if err := r.PostCommitStatus(ctx, rc.Commit, rc.Outcome, rc.StatusDescription()); err != nil {
		r.Logger.Warn("posting commit status", "commit", rep.IaC.NewHEAD, "error", err)
	}
}

// token resolves the GitHub token from the live config, falling back to the
// secrets store.
func (r *Runner) token() string {
	if cfg := r.Config.Load(); cfg != nil && cfg.Server.GithubToken != "" {
		return cfg.Server.GithubToken
	}
	if token, err := r.Secrets.Get("herald/github_token"); err == nil {
		return token
	}
	return ""
}

func (r *Runner) ensureCaddy(ctx context.Context, cfg *config.Config) string {
	if !cfg.NeedsProxy() {
		return "not needed"
	}
	mgr := &caddy.CaddyManager{Config: cfg, Logger: r.Logger, HeraldPort: r.HeraldPort, Secrets: r.Secrets}
	running, err := mgr.IsRunning(ctx)
	if err != nil {
		return "error checking: " + err.Error()
	}
	// With server.tls, re-apply even while running so a Hetzner token stored or
	// removed since the last pass switches Caddy between DNS-01 and stock. When
	// nothing changed, the pinned image build is cached and compose leaves the
	// container running, so this is cheap.
	// Routes and label changes need the same: compose recreates Caddy only when
	// the rendered file changed.
	if running && cfg.Server.TLS == nil && !mgr.ComposeStale() {
		return "running"
	}
	if err := mgr.Start(ctx); err != nil {
		return "failed to start: " + err.Error()
	}
	return "started"
}

// acmeAccountKey is where the backup of Caddy's ACME account lives in the
// secrets store.
const acmeAccountKey = "herald/caddy_acme_account"

// syncACMEAccount keeps a copy of Caddy's ACME account outside the caddy_data
// volume, and restores it when the volume comes up empty. The account key exists
// nowhere else: lose the volume and Caddy silently registers a new account, which
// invalidates any CAA accounturi pin and re-issues every certificate at once —
// straight into Let's Encrypt's per-domain weekly limit.
//
// This protects against volume loss, not host loss: the backup lands in the
// secrets store under the data dir, so a full host rebuild still needs that
// restored from wherever you keep it.
func (r *Runner) syncACMEAccount(ctx context.Context, rep *Report) {
	live, err := caddy.ExportACMEAccount(ctx)
	if err != nil {
		rep.addErr("reading Caddy ACME account: %v", err)
		return
	}
	backup, _ := r.Secrets.Get(acmeAccountKey)

	if len(live) == 0 {
		if backup == "" {
			return // nothing issued yet; nothing to protect
		}
		r.Logger.Warn("caddy has no ACME account but a backup exists; restoring",
			"hint", "the caddy_data volume was recreated")
		if err := caddy.ImportACMEAccount(ctx, backup); err != nil {
			rep.addErr("restoring Caddy ACME account: %v", err)
			return
		}
		// Not an error, but the operator must see it: the volume was recreated.
		rep.Caddy += " (ACME account restored from backup — caddy_data had been recreated)"
		return
	}

	if live != backup {
		if err := r.Secrets.Set(acmeAccountKey, live); err != nil {
			rep.addErr("backing up Caddy ACME account: %v", err)
			return
		}
		r.Logger.Info("backed up Caddy ACME account to the secrets store")
	}
}

// surveyCertificates records TLS health so a failing renewal shows up in the
// pass — and therefore in last-sync.json — instead of only when someone thinks
// to run doctor.
func surveyCertificates(ctx context.Context) CertResult {
	var res CertResult

	certs, err := caddy.ListCertificates(ctx)
	if err != nil {
		res.Error = err.Error()
	}
	res.Total = len(certs)
	for _, c := range certs {
		if res.NextExpiry.IsZero() || c.NotAfter.Before(res.NextExpiry) {
			res.NextExpiry = c.NotAfter
		}
		switch {
		case c.Expired():
			res.Expired = append(res.Expired, c.Name())
		case c.Remaining() < caddy.ExpiryThreshold:
			res.Expiring = append(res.Expiring, c.Name())
		}
	}

	if rerr, err := caddy.RecentRenewalError(ctx, caddy.RenewalErrorWindow); err == nil && rerr != nil {
		res.RenewalError = rerr.Detail
		if rerr.Identifier != "" {
			res.RenewalError = rerr.Identifier + ": " + rerr.Detail
		}
	}
	return res
}

func (r *Runner) reconcileWebhooks(ctx context.Context, cfg *config.Config, opts Options, rep *Report) {
	desired := cfg.GitHubRepos(r.IaCRepo)
	if opts.Webhooks == ReconcileOff || cfg.Server.GithubToken == "" || len(desired) == 0 {
		rep.Webhooks.Skipped = true
		return
	}

	statePath := status.WebhookStatePath(r.DataDir)
	prev, err := status.LoadWebhookState(statePath)
	if err != nil {
		rep.Webhooks.Error = err.Error()
		return
	}
	known := make(map[string]int64, len(prev.Repos))
	for repo, e := range prev.Repos {
		known[repo] = e.ID
	}

	if opts.Webhooks == ReconcileDelta && sameRepoSet(known, desired) {
		rep.Webhooks.Skipped = true
		return
	}

	client := github.NewGitHubClient(cfg.Server.GithubToken, r.Logger)
	results, current, err := github.ReconcileWebhooks(ctx, cfg, r.Secrets, client, false, r.IaCRepo, known)
	if err != nil {
		rep.Webhooks.Error = err.Error()
		return
	}

	for _, res := range results {
		switch res.Action {
		case "exists":
			rep.Webhooks.Synced++
		case "created":
			rep.Webhooks.Created++
		case "pruned":
			rep.Webhooks.Pruned++
		case "error":
			rep.Webhooks.Errors++
			rep.addErr("webhook %s: %v", res.Repo, res.Error)
		}
	}

	ws := &status.WebhookState{SyncedAt: time.Now().UTC(), Repos: make(map[string]status.WebhookEntry, len(current))}
	for repo, id := range current {
		ws.Repos[repo] = status.WebhookEntry{ID: id, Registered: true}
	}
	if err := status.SaveWebhookState(statePath, ws); err != nil {
		rep.addErr("saving webhook state: %v", err)
	}
}

// deployStacks compares every stack with its record, hands the new and the
// changed ones to the deployer and waits for their results. The deployer decides
// what this trigger may deploy. A stack with a broken entry goes there too: that
// is what blocks it. started is called once the deploys are submitted.
func (r *Runner) deployStacks(ctx context.Context, cfg *config.Config, opts Options, rep *Report, started func()) {
	repoDir := config.DataDir(r.DataDir).Repo()
	names := maps.Clone(cfg.InvalidStacks)
	if names == nil {
		names = map[string]error{}
	}
	for name := range cfg.Stacks {
		names[name] = cfg.InvalidStacks[name]
	}

	waits := map[int]func(context.Context) deployer.Result{}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		sr := StackReport{Name: name, Compared: deployer.Changed}
		if names[name] == nil {
			sr.Compared = r.compare(ctx, cfg, repoDir, name)
		}
		if sr.Compared != deployer.Same {
			sr.Result = &deployer.Result{Stack: name, Outcome: deployer.Deploying}
			waits[len(rep.Stacks)] = r.Deployer.DeployAsync(deployer.Request{Stack: name, Trigger: opts.Trigger, Commit: rep.IaC.NewHEAD})
		}
		rep.Stacks = append(rep.Stacks, sr)
	}
	if len(waits) == 0 {
		return
	}
	started()
	// A deploy still running when ctx ends stays "deploying".
	for i, wait := range waits {
		res := wait(ctx)
		rep.Stacks[i].Result = &res
	}
}

func (r *Runner) compare(ctx context.Context, cfg *config.Config, repoDir, name string) deployer.Comparison {
	stack, inst := cfg.Stacks[name], deployer.StackInstance(cfg, name)
	if err := inst.AdoptOldRecord(stack); err != nil {
		r.Logger.Warn("keeping the record of an older Herald", "stack", name, "error", err)
	}
	rec, err := inst.Record()
	if err != nil {
		return deployer.Changed // the deploy fails on it too, and says so
	}
	if rec.Stopped() {
		// It is down on purpose. Only a push that changes it has to hear that.
		approved := *rec
		approved.Approved = time.Now()
		rec = &approved
	}
	compared, err := deployer.Compare(ctx, repoDir, stack, rec)
	if err != nil {
		r.Logger.Warn("comparing the stack failed; treating it as changed", "stack", name, "error", err)
	}
	return compared
}

// gitHEAD returns the HEAD commit of repoDir, or "" if unavailable. The full
// hash, because it names the commit to GitHub and in a push's receipt.
func gitHEAD(ctx context.Context, repoDir string) string {
	out, err := githelper.CmdWithAuth(ctx, "", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func sameRepoSet(known map[string]int64, desired []string) bool {
	if len(known) != len(desired) {
		return false
	}
	for _, repo := range desired {
		if _, ok := known[repo]; !ok {
			return false
		}
	}
	return true
}
