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
			if err != nil && len(Cfg.GitHubRepos(getIaCRepo(dataDir))) > 0 {
				return fmt.Errorf("webhook secret not configured. Run: herald secret set herald/webhook_secret")
			}
		}

		// live is the authoritative config shared by every daemon component. The
		// maintenance pass publishes reloads here so handlers never race a swap.
		live := config.NewLive(Cfg)

		// deployLimiter bounds actual simultaneous deployments (unlike the
		// webhook dispatch below, which returns immediately).
		deployLimiter := deployer.NewLimiter(deployer.MaxConcurrentDeployments)

		d := &deployer.Deployer{
			Quadlet: quadletRuntime(),
			Native:  nativeRuntime(),
			Config:  live,
			Secrets: store,
			Logger:  slog.Default(),
			DataDir: dataDir,
			Limiter: deployLimiter,
		}

		// Public availability page: a single unauthenticated endpoint exposing only
		// the up/degraded/down state of stacks that opted in via availability.public.
		// Operational detail lives in the CLI (herald status / herald doctor).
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
			IaCRepo:    getIaCRepo(dataDir),
			HeraldPort: listenPort,
		}
		if runner.IaCRepo != "" {
			runner.PostCommitStatus = func(ctx context.Context, sha, state, description string) error {
				return setCommitStatus(ctx, live.Load(), runner.IaCRepo, sha, "", state, description)
			}
		}

		// serverPush applies a push to the server repo, whichever way it arrived.
		serverPush := func() maintenance.Receipt {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()
			rep := runner.Run(ctx, maintenance.Options{
				Pull:            true,
				Webhooks:        maintenance.ReconcileDelta,
				RedeployChanged: true,
			})
			receipt := rep.Receipt(config.DataDir(dataDir).Repo())
			slog.Info("IaC push: maintenance pass complete",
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
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
				defer cancel()
				reportAppDeploy(ctx, d.DeployAsync(req.StackName, req.Ref), func(state, description string) {
					// Best-effort: a GitHub outage must not hide a deploy that worked.
					if err := setCommitStatus(ctx, live.Load(), req.Repo, req.Commit, req.StackName, state, description); err != nil {
						slog.Warn("posting commit status", "stack", req.StackName, "commit", req.Commit, "error", err)
					}
				})
			},
			IaCRepo:   getIaCRepo(dataDir),
			OnIaCPush: func() { serverPush() },
			OnSync:    func() any { return serverPush() },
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

		// Startup maintenance pass: recover any server-repo changes missed while
		// the daemon was offline. Runs in the background so the webhook endpoint is
		// immediately responsive.
		go func() {
			mctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
			defer cancel()
			rep := runner.Run(mctx, maintenance.Options{
				Pull:            true,
				Webhooks:        maintenance.ReconcileFull,
				RedeployChanged: true,
			})
			slog.Info("startup maintenance complete",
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

// reportAppDeploy waits for a deploy an app push started and posts its progress
// and result. The error itself stays in the log: an app repo can be public.
func reportAppDeploy(ctx context.Context, wait func(context.Context) error, post func(state, description string)) {
	post(maintenance.OutcomePending, "deploying")
	err := wait(ctx)
	if err == nil {
		post(maintenance.OutcomeSuccess, "deployed")
		return
	}
	message := "deploy failed"
	if stage := (*deployer.StageError)(nil); errors.As(err, &stage) {
		message += " at " + stage.Stage
	}
	post(maintenance.OutcomeFailure, message+"; the error is in the server's journal")
}

// getIaCRepo reads the git remote URL from the IaC repo clone and returns the
// GitHub full name (e.g. "nogo/srv2"), or "" if unavailable.
func getIaCRepo(dataDir string) string {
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

// effectivePort returns the port Herald listens on: the configured port, or the
// default if unset. Used to generate Caddy's herald upstream when ensuring Caddy.
func effectivePort() int {
	if Cfg != nil && Cfg.Server.Port != 0 {
		return Cfg.Server.Port
	}
	return config.DefaultPort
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
