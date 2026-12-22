package cmd

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	"github.com/nogo/herald/internal/ui"
	"github.com/spf13/cobra"
)

var deployAll, deployJSON bool

var deployCmd = &cobra.Command{
	Use:   "deploy [stack]",
	Short: "Deploy a stack, and allow pushes to deploy it from now on",
	Long: `Check and deploy one stack, or every stack with --all.

The first deploy of a stack on this server is always this command. It approves
the stack: from then on, pushes may deploy it. 'herald down' takes that back.

The exit code is 1 when a stack is blocked (a check failed, the running app is
untouched) or failed (the app may be down). With --json, the result goes to
stdout as JSON and the progress to stderr.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		names := configuredStacks(Cfg)
		switch {
		case deployAll && len(args) > 0:
			return fmt.Errorf("give a stack or --all, not both")
		case deployAll:
		case len(args) == 0:
			return listStacks(cmd.OutOrStdout(), names)
		case !slices.Contains(names, args[0]):
			return fmt.Errorf("stack %q not found. Available: %s", args[0], strings.Join(names, ", "))
		default:
			names = args
		}

		progress := cmd.OutOrStdout()
		if deployJSON {
			progress = cmd.ErrOrStderr()
		}
		d := newDeployer(config.NewLive(Cfg), quietLogger())
		results := []deployer.Result{}
		bad := false
		for _, name := range names {
			d.UI = ui.NewTTY(progress)
			fmt.Fprintf(progress, "Deploying %s...\n", name)
			res := d.Deploy(cmd.Context(), deployer.Request{Stack: name, Trigger: deployer.TriggerCommand})
			if res.Outcome.Bad() {
				bad = true
				if res.Step == "" {
					fmt.Fprintf(progress, "  %s\n", res.Message) // no step has shown it
				}
			}
			fmt.Fprintln(progress)
			results = append(results, res)
		}
		if deployJSON {
			if err := printJSON(cmd.OutOrStdout(), map[string]any{"stacks": results}); err != nil {
				return err
			}
		}
		if bad {
			return reported(cmd)
		}
		return nil
	},
}

// configuredStacks lists every stack with an entry, a broken one included.
func configuredStacks(cfg *config.Config) []string {
	names := map[string]bool{}
	for name := range cfg.Stacks {
		names[name] = true
	}
	for name := range cfg.InvalidStacks {
		names[name] = true
	}
	return slices.Sorted(maps.Keys(names))
}

func listStacks(w io.Writer, names []string) error {
	if len(names) == 0 {
		fmt.Fprintln(w, "No stacks configured.")
		return nil
	}
	fmt.Fprintln(w, "Available stacks:")
	for _, name := range names {
		fmt.Fprintf(w, "  %s\n", name)
	}
	return nil
}

func init() {
	deployCmd.GroupID = "stacks"
	rootCmd.AddCommand(deployCmd)
	deployCmd.Flags().BoolVar(&deployAll, "all", false, "Deploy every configured stack, one after the other")
	deployCmd.Flags().BoolVar(&deployJSON, "json", false, "Print the result as JSON on stdout")
}
