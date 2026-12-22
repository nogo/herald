package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/maintenance"
	"github.com/nogo/herald/internal/sockhttp"
	"github.com/spf13/cobra"
)

// signalTimeout outlasts a sync with its deploys (30 minutes) that
// first had to wait for another one.
const signalTimeout = time.Hour

var syncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Pull the server repo, deploy what changed, and show the result",
	Args:  cobra.NoArgs,
	Long: `Ask the local daemon to pull the server repo and deploy what changed, wait for
it, and print a receipt: which stacks deployed, failed, or need a deploy by hand.
The last line, after "herald-receipt: ", is the same as JSON.

The bare server repo's post-receive hook runs this, so git push shows it. The
exit code is 1 when something is blocked or failed; git push itself cannot pass
that on, the commits have already landed. Interrupting it does not stop the
deploys.`,
	RunE: runSync,
}

// signalCmd is the name sync had in the hooks. Bare repos from before
// 6.0 still call it.
var signalCmd = &cobra.Command{
	Use:    "signal",
	Short:  "Old name of sync",
	Args:   cobra.NoArgs,
	Hidden: true,
	RunE:   runSync,
}

func runSync(cmd *cobra.Command, args []string) error {
	fmt.Fprintln(cmd.OutOrStdout(), "herald: deploying, waiting for the result (Ctrl-C does not stop it)")
	receipt, err := signalSync(cmd.Context(), config.DataDir(dataDir).ControlSocket())
	if err != nil {
		return err
	}
	if err := receipt.Render(cmd.OutOrStdout()); err != nil {
		return err
	}
	if receipt.Outcome == maintenance.OutcomeFailure {
		return reported(cmd)
	}
	return nil
}

// signalSync posts /sync to the daemon's control socket and returns what became
// of the push.
func signalSync(ctx context.Context, socket string) (maintenance.Receipt, error) {
	client := sockhttp.Client(socket, signalTimeout)
	defer client.CloseIdleConnections()
	receipt, err := sockhttp.Post[struct{}, maintenance.Receipt](ctx, client, "/sync", struct{}{})
	if err != nil {
		return receipt, fmt.Errorf("asking the local daemon at %s: %w; check herald serve is running with the same --data-dir and that you run this as the herald user", socket, err)
	}
	return receipt, nil
}

func init() {
	syncCmd.GroupID = "daemon"
	rootCmd.AddCommand(syncCmd, signalCmd)
}
