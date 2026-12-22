package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/availability"
	"github.com/nogo/herald/internal/caddy"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	githelper "github.com/nogo/herald/internal/git"
	"github.com/nogo/herald/internal/github"
	"github.com/nogo/herald/internal/maintenance"
	"github.com/nogo/herald/internal/status"
	"github.com/nogo/herald/internal/web"
	"github.com/nogo/herald/internal/webhook"
	"github.com/spf13/cobra"
)

var port int
var noHTTP bool

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start webhook listener and deploy daemon",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true

		// Resolve port: CLI flag overrides config.
		listenPort := Cfg.Server.Port
		if cmd.Flags().Changed("port") {
			listenPort = port
		}

		if err := checkListener(Cfg); err != nil {
			return err
		}
		store := openStore(dataDir)
		var secret string
		if !noHTTP {
			var err error
			secret, err = store.Get("herald/webhook_secret")
			if err != nil && len(Cfg.GitHubRepos(getServerRepo(dataDir))) > 0 {
				return fmt.Errorf("webhook secret not configured. Run: herald secret set herald/webhook_secret")
			}
		}

		// live is the authoritative config shared by every daemon component. The
		// sync publishes reloads here so handlers never race a swap.
		live := config.NewLive(Cfg)

		// deployLimiter bounds actual simultaneous deployments (unlike the
		// webhook dispatch below, which returns immediately).
		deployLimiter := deployer.NewLimiter(deployer.MaxConcurrentDeployments)

		d := newDeployer(live, slog.Default())
		d.Limiter = deployLimiter

		// Public availability page: a single unauthenticated endpoint exposing only
		// the up/degraded/down state of stacks that opted in via availability.public.
		// Operational detail lives in the CLI (herald status).
		caddyMgr := &caddy.CaddyManager{
			Config:     Cfg,
			Logger:     slog.Default(),
			HeraldPort: listenPort,
			Secrets:    store,
		}
		collector := &status.StatusCollector{
			Config:  live,
			DataDir: dataDir,
			Logger:  slog.Default(),
			Caddy:   caddyMgr,
		}
		webHandler := web.NewWebHandler(collector, live, slog.Default())
		if !noHTTP && webHandler != nil {
			slog.Info("public status page enabled")
		}

		runner := &maintenance.Runner{
			DataDir:  dataDir,
			Logger:   slog.Default(),
			Secrets:  store,
			Deployer: d,
			Config:   live,
			Reload: func() (*config.Config, error) {
				cfg, err := LoadConfigWithToken(cfgFile, dataDir)
				if err != nil {
					return nil, err
				}
				return cfg, checkListener(cfg)
			},
			ServerRepo: getServerRepo(dataDir),
			HeraldPort: listenPort,
		}
		if runner.ServerRepo != "" {
			runner.PostCommitStatus = func(ctx context.Context, sha, state, description string) error {
				return setCommitStatus(ctx, live.Load(), runner.ServerRepo, sha, "", state, description)
			}
		}

		// answers counts the pushes that wait for their result, so that a stop
		// does not leave their commits on pending.
		var answers sync.WaitGroup

		// serverPush applies a push to the server repo, whichever way it arrived.
		serverPush := func() maintenance.Receipt {
			answers.Add(1)
			defer answers.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()
			rep := runner.Run(ctx, maintenance.Options{
				Trigger:  deployer.TriggerServerPush,
				Pull:     true,
				Webhooks: maintenance.ReconcileDelta,
			})
			receipt := rep.Receipt(config.DataDir(dataDir).Repo())
			slog.Info("server push: sync ended",
				"outcome", receipt.Outcome,
				"message", receipt.Message,
				"webhooks_created", rep.Webhooks.Created,
				"webhooks_pruned", rep.Webhooks.Pruned,
				"orphans", len(rep.Orphans))
			return receipt
		}

		srv := &webhook.Server{
			Config:  live,
			Secret:  secret,
			Verbose: verbose,
			Web:     webHandler,
			OnDeploy: func(req webhook.DeployRequest) {
				answers.Add(1)
				defer answers.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
				defer cancel()
				wait := d.DeployAsync(deployer.Request{Stack: req.StackName, Trigger: deployer.TriggerAppPush, Ref: req.Ref, Commit: req.Commit})
				reportAppDeploy(ctx, wait, func(state, description string) {
					// Best-effort: a GitHub outage must not hide a deploy that worked.
					if err := setCommitStatus(ctx, live.Load(), req.Repo, req.Commit, req.StackName, state, description); err != nil {
						slog.Warn("posting commit status", "stack", req.StackName, "commit", req.Commit, "error", err)
					}
				})
			},
			ServerRepo:   getServerRepo(dataDir),
			OnServerPush: func() { serverPush() },
			OnSync:       func() any { return serverPush() },
		}

		// Before anything can start a new deploy: what is unfinished now was
		// interrupted by the last stop.
		interrupted, err := deployer.EndInterrupted(Cfg.Server.ServicesDir)
		if err != nil {
			slog.Warn("closing interrupted deploys", "error", err)
		}

		addr := fmt.Sprintf("%s:%d", Cfg.Server.Bind, listenPort)
		// Deadlines keep a slow or idle client from holding a connection open;
		// webhook bodies are at most 10 MB, so 30 s to read one is generous.
		httpSrv := &http.Server{
			Addr:              addr,
			Handler:           srv.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       2 * time.Minute,
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		// No write deadline: /sync answers when the deploys have ended. Its
		// requests end with ctx, so a push in progress cannot hold up shutdown.
		controlSrv := &http.Server{
			Handler:           srv.ControlHandler(),
			ReadHeaderTimeout: 10 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return ctx },
		}

		var ln net.Listener
		if !noHTTP {
			var err error
			ln, err = net.Listen("tcp", addr)
			if err != nil {
				return fmt.Errorf("listen %s: %w", addr, err)
			}
		} else {
			addr = "disabled"
		}
		controlPath := config.DataDir(dataDir).ControlSocket()
		controlLn, err := webhook.ListenControl(controlPath)
		if err != nil {
			if ln != nil {
				ln.Close()
			}
			return err
		}
		slog.Info("herald ready, listening on", "addr", addr, "control", controlPath)

		// Record each public stack's state for the 90-day history on the page.
		go availability.NewLog(dataDir).Run(ctx, time.Minute, live, collector.Collect, slog.Default())

		for _, served := range []struct {
			srv *http.Server
			ln  net.Listener
		}{{httpSrv, ln}, {controlSrv, controlLn}} {
			if served.ln == nil {
				continue
			}
			go func() {
				if err := served.srv.Serve(served.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					slog.Error("server error", "error", err)
					stop()
				}
			}()
		}

		// Startup sync: recover any server-repo changes missed while
		// the daemon was offline. Runs in the background so the webhook endpoint is
		// immediately responsive.
		go func() {
			mctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
			defer cancel()
			answer := answerInterrupted(mctx, live.Load(), runner.ServerRepo, interrupted, setCommitStatus)
			rep := runner.Run(mctx, maintenance.Options{
				Trigger:  deployer.TriggerDaemonStart,
				Pull:     true,
				Webhooks: maintenance.ReconcileFull,
				Answer:   answer,
			})
			slog.Info("startup sync ended",
				"caddy", rep.Caddy,
				"webhooks_synced", rep.Webhooks.Synced,
				"webhooks_created", rep.Webhooks.Created,
				"webhooks_pruned", rep.Webhooks.Pruned,
				"orphans", len(rep.Orphans))
		}()

		<-ctx.Done()
		stop()

		if cause := context.Cause(ctx); cause != nil {
			slog.Info("herald server stopping", "cause", cause)
		}

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Shutdown closes the control listener, which removes its socket file.
		err = errors.Join(httpSrv.Shutdown(shutdownCtx), controlSrv.Shutdown(shutdownCtx))
		if err != nil {
			return fmt.Errorf("server shutdown: %w", err)
		}

		// Stop admitting new deployment work before waiting for what's already
		// admitted to drain, so a detached callback racing shutdown cannot start a
		// build after this considers deployment work finished.
		deployLimiter.Close()
		deployLimiter.Wait()
		waitAtMost(&answers, 10*time.Second)
		slog.Info("herald server stopped")
		return nil
	},
}

// setCommitStatus shows an outcome next to a commit on GitHub, as
// herald/<server> for the server repo and herald/<server>/<stack> for an app.
// Without a GitHub token it does nothing.
func setCommitStatus(ctx context.Context, cfg *config.Config, repo, sha, stack, state, description string) error {
	if cfg.Server.GithubToken == "" {
		return nil
	}
	name := "herald/" + cfg.Server.Name
	if stack != "" {
		name += "/" + stack
	}
	client := github.NewGitHubClient(cfg.Server.GithubToken, slog.Default())
	return client.SetCommitStatus(ctx, repo, sha, github.CommitStatus{State: state, Description: description, Context: name})
}

// waitAtMost waits for wg, but no longer than d.
func waitAtMost(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// reportAppDeploy waits for a deploy an app push started and posts its progress
// and result. The error itself stays on the server: an app repo can be public.
func reportAppDeploy(ctx context.Context, wait func(context.Context) deployer.Result, post func(state, description string)) {
	post(maintenance.OutcomePending, "deploying")
	if res := wait(ctx); res.Outcome != deployer.Deploying {
		post(appStatus(res.Outcome, res.Step))
	}
}

// appStatus is how a commit of an app repo shows an outcome.
func appStatus(outcome deployer.Outcome, step string) (state, description string) {
	switch outcome {
	case deployer.Deployed:
		return maintenance.OutcomeSuccess, "deployed"
	case deployer.NeedsDeploy:
		return maintenance.OutcomeSuccess, "needs deploy: a person has to start it on the server"
	}
	description = string(outcome)
	if step != "" {
		description += " at " + step
	}
	return maintenance.OutcomeFailure, description + "; herald status on the server says why"
}

// answerInterrupted gives the commits of interrupted deploys their failure, which
// would stay on pending otherwise. It reports whether one of them came from the
// server repo: the sync that follows deploys it again and has the last word.
func answerInterrupted(ctx context.Context, cfg *config.Config, serverRepo string, interrupted []deployer.Interrupted,
	post func(ctx context.Context, cfg *config.Config, repo, sha, stack, state, description string) error) (serverPush bool) {
	for _, i := range interrupted {
		slog.Warn("a deploy was interrupted", "stack", i.Stack, "step", i.Attempt.Step, "trigger", i.Attempt.Trigger)
		repo, stack := serverRepo, ""
		state, description := maintenance.OutcomeFailure, i.Stack+": failed at "+i.Attempt.Step+": "+i.Attempt.Message
		switch i.Attempt.Trigger {
		case deployer.TriggerAppPush:
			repo, stack = cfg.Stacks[i.Stack].Repo, i.Stack
			state, description = appStatus(deployer.Failed, i.Attempt.Step)
		case deployer.TriggerCommand:
			continue // nobody waits for it on GitHub
		default:
			serverPush = true
		}
		if repo == "" || i.Attempt.Commit == "" {
			continue
		}
		if err := post(ctx, cfg, repo, i.Attempt.Commit, stack, state, description); err != nil {
			slog.Warn("posting commit status", "stack", i.Stack, "commit", i.Attempt.Commit, "error", err)
		}
	}
	return serverPush
}

// getServerRepo reads the git remote URL from the server repo clone and returns the
// GitHub full name (e.g. "nogo/srv2"), or "" if unavailable.
func getServerRepo(dataDir string) string {
	repoDir := config.DataDir(dataDir).Repo()
	cmd := githelper.CmdWithAuth(context.Background(), "", repoDir, "remote", "get-url", "origin")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return parseGitHubRepo(strings.TrimSpace(string(out)))
}

// parseGitHubRepo extracts "owner/repo" from a GitHub clone URL.
func parseGitHubRepo(rawURL string) string {
	rawURL = strings.TrimSuffix(rawURL, ".git")
	if after, ok := strings.CutPrefix(rawURL, "https://github.com/"); ok {
		return after
	}
	// git@github.com:owner/repo
	if idx := strings.Index(rawURL, "@github.com:"); idx >= 0 {
		return rawURL[idx+len("@github.com:"):]
	}
	return ""
}

func checkListener(cfg *config.Config) error {
	if noHTTP && cfg.Server.DeployDomain != "" {
		return errors.New("server.deploy_domain requires HTTP, remove --no-http from the Herald service")
	}
	return nil
}

func init() {
	serveCmd.Flags().BoolVar(&noHTTP, "no-http", false, "Only listen on the local control socket (no webhooks, health or status page)")
	serveCmd.GroupID = "daemon"
	rootCmd.AddCommand(serveCmd)
	serveCmd.Flags().IntVar(&port, "port", config.DefaultPort, "Port to listen on")
}
