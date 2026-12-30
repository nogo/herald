// Package cmd provides local management commands and helper entry points.
package cmd

import (
	"context"
	"fmt"

	"github.com/nogo/herald/internal/helper"
	"github.com/nogo/herald/internal/secrets"
	"github.com/spf13/cobra"
)

type application struct{}

// openStore opens the secret store, which only root can read.
func openStore() (*secrets.Store, error) {
	if err := requireRoot(); err != nil {
		return nil, err
	}
	return secrets.NewStore(helper.DefaultDir), nil
}

// usageHint wraps every command's argument check so a wrong number of
// arguments points at that command's --help. Root's own check is left alone:
// cobra already suggests commands for a typo there.
func usageHint(c *cobra.Command) {
	if c.HasParent() && c.Args != nil {
		check := c.Args
		c.Args = func(cmd *cobra.Command, args []string) error {
			if err := check(cmd, args); err != nil {
				return fmt.Errorf("%w, see %s --help", err, cmd.CommandPath())
			}
			return nil
		}
	}
	for _, sub := range c.Commands() {
		usageHint(sub)
	}
}

// usageTemplate matches the look of herald help.
const usageTemplate = `{{if .HasAvailableSubCommands}}{{range .Commands}}{{if .IsAvailableCommand}}  {{rpad .Name .NamePadding}} {{.Short}}
{{end}}{{end}}
  {{.CommandPath}} COMMAND --help explains one command.
{{else}}  {{.UseLine}}
{{end}}{{if .HasAvailableLocalFlags}}
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}
{{end}}`

// Execute runs one independent Herald invocation. The caller prints the error.
func Execute(ctx context.Context, args []string) error {
	cli := application{}
	root := &cobra.Command{Use: "herald", SilenceUsage: true, SilenceErrors: true}
	root.SetUsageTemplate(usageTemplate)
	cli.addSecret(root)
	cli.addHelper(root)
	cli.addExecCreds(root)
	cli.addVersion(root)
	usageHint(root)
	root.SetArgs(args)
	return root.ExecuteContext(ctx)
}
