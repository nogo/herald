package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"text/tabwriter"

	"github.com/nogo/herald/internal/github"
	"github.com/nogo/herald/internal/status"
	"github.com/spf13/cobra"
)

var webhooksCmd = &cobra.Command{
	Use:   "webhooks",
	Short: "Manage GitHub webhooks",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		cmd.Help()
	},
}

var webhooksSyncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Register missing webhooks and remove stale ones",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if Cfg.Server.GithubToken == "" {
			return fmt.Errorf("GitHub token not configured. Run 'herald auth login' or set GITHUB_TOKEN environment variable")
		}

		store := openStore(dataDir)
		client := github.NewGitHubClient(Cfg.Server.GithubToken, slog.Default())

		force, _ := cmd.Flags().GetBool("force")
		serverRepo := getServerRepo(dataDir)

		wsPath := status.WebhookStatePath(dataDir)
		var known map[string]int64
		if prev, err := status.LoadWebhookState(wsPath); err != nil {
			// This run writes a good file again; only the stale hooks in it are lost.
			fmt.Fprintf(os.Stderr, "warning: stale webhooks are not removed: %v\n", err)
		} else {
			known = prev.IDs()
		}
		results, current, err := github.ReconcileWebhooks(context.Background(), Cfg, store, client, force, serverRepo, known)
		if err != nil {
			return err
		}

		fmt.Fprintln(cmd.OutOrStdout(), "Webhooks synced:")
		for _, r := range results {
			suffix := ""
			if serverRepo != "" && r.Repo == serverRepo {
				suffix = " (server repo)"
			}
			switch r.Action {
			case "exists":
				fmt.Fprintf(cmd.OutOrStdout(), "  %-30s ✓ exists (id: %d)%s\n", r.Repo, r.ID, suffix)
			case "created":
				fmt.Fprintf(cmd.OutOrStdout(), "  %-30s + created (id: %d)%s\n", r.Repo, r.ID, suffix)
			case "pruned":
				fmt.Fprintf(cmd.OutOrStdout(), "  %-30s - removed (id: %d)\n", r.Repo, r.ID)
			case "error":
				fmt.Fprintf(cmd.OutOrStdout(), "  %-30s ! error: %v%s\n", r.Repo, r.Error, suffix)
			}
		}
		// herald status reads it, and the next sync knows from it what to remove.
		if err := status.SaveWebhookState(wsPath, status.NewWebhookState(current)); err != nil {
			fmt.Fprintf(os.Stderr, "warning: saving webhook state: %v\n", err)
		}

		return nil
	},
}

var webhooksListCmd = &cobra.Command{
	Use:   "list",
	Short: "List webhook status for all repos in config",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if Cfg.Server.GithubToken == "" {
			return fmt.Errorf("GitHub token not configured. Run 'herald auth login' or set GITHUB_TOKEN environment variable")
		}

		client := github.NewGitHubClient(Cfg.Server.GithubToken, slog.Default())
		serverRepo := getServerRepo(dataDir)
		statuses := github.ListWebhookStatuses(context.Background(), Cfg, client, serverRepo)

		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "Repo\tWebhook URL\tStatus\tKind")
		hasErrors := false
		for _, s := range statuses {
			kind := "stack"
			if serverRepo != "" && s.Repo == serverRepo {
				kind = "server repo"
			}
			switch {
			case s.Error != nil:
				hasErrors = true
				fmt.Fprintf(w, "%s\t%s\terror: %v\t%s\n", s.Repo, "-", s.Error, kind)
			case s.Found:
				state := "active"
				if !s.Active {
					state = "inactive"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", s.Repo, s.URL, state, kind)
			default:
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", s.Repo, "-", "not registered", kind)
			}
		}
		w.Flush()

		if hasErrors {
			return fmt.Errorf("one or more repos could not be queried")
		}
		return nil
	},
}

func init() {
	webhooksSyncCmd.Flags().Bool("force", false, "Delete and recreate all webhooks (use after changing webhook secret)")
	webhooksCmd.AddCommand(webhooksSyncCmd, webhooksListCmd)
	webhooksCmd.GroupID = "infra"
	rootCmd.AddCommand(webhooksCmd)
}
