package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
)

var (
	commit = "unknown"
	tag    = ""
	date   = "unknown"
)

func (cli *application) addVersion(rootCmd *cobra.Command) {
	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print herald version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			switch {
			case tag != "" && commit != "unknown":
				fmt.Fprintf(cmd.OutOrStdout(), "herald %s (%s) built %s\n", tag, commit, date)
			case tag != "":
				fmt.Fprintf(cmd.OutOrStdout(), "herald %s built %s\n", tag, date)
			case commit != "unknown":
				fmt.Fprintf(cmd.OutOrStdout(), "herald dev (%s) built %s\n", commit, date)
			default:
				fmt.Fprintln(cmd.OutOrStdout(), "herald dev (unknown build)")
			}
		},
	}

	rootCmd.AddCommand(versionCmd)
}
