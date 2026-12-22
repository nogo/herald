package cmd

import (
	"fmt"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/ui"
	"github.com/spf13/cobra"
)

var downVolumes bool

var downCmd = &cobra.Command{
	Use:   "down <stack>",
	Short: "Stop a stack, and keep pushes from starting it again",
	Long: `Stop a stack: remove its containers, or its units.

The deploy directory (repo, .env, secrets) is preserved. No push starts the
stack again; 'herald deploy <stack>' does. This also removes an orphan, a stack
that is no longer in config.yml.

Use --volumes to also remove named Docker volumes (databases, uploads).
This is irreversible without a backup.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		d := newDeployer(config.NewLive(Cfg), quietLogger())
		d.UI = ui.NewTTY(cmd.OutOrStdout())
		fmt.Fprintf(cmd.OutOrStdout(), "Stopping %s...\n", args[0])
		return d.Down(cmd.Context(), args[0], downVolumes)
	},
}

func init() {
	downCmd.GroupID = "stacks"
	rootCmd.AddCommand(downCmd)
	downCmd.Flags().BoolVar(&downVolumes, "volumes", false, "Also remove named volumes (irreversible without a backup)")
}
