package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/maintenance"
	"github.com/nogo/herald/internal/sockhttp"
	"github.com/spf13/cobra"
)

// signalTimeout outlasts a maintenance pass with its deploys (30 minutes) that
// first had to wait for another one.
const signalTimeout = time.Hour

var signalCmd = &cobra.Command{
	Use:   "signal",
	Short: "Ask the local daemon to sync the server repo, and show the result",
	Args:  cobra.NoArgs,
	Long: `Ask the local daemon to pull the server repo and deploy what changed, wait for
it, and print a receipt: which stacks deployed, failed, or need a deploy by hand.
The last line, after "herald-receipt: ", is the same as JSON.

The bare server repo's post-receive hook runs this, so git push shows it. The
exit code is 1 when the push failed; git push itself cannot pass that on, the
commits have already landed. Interrupting it does not stop the deploys.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		fmt.Fprintln(cmd.OutOrStdout(), "herald: deploying, waiting for the result (Ctrl-C does not stop it)")
		receipt, err := signalSync(cmd.Context(), config.DataDir(dataDir).ControlSocket())
		if err != nil {
			return err
		}
		if err := receipt.Render(cmd.OutOrStdout()); err != nil {
			return err
		}
		if receipt.Outcome == maintenance.OutcomeFailure {
			cmd.SilenceErrors = true // the receipt has said it
			return errors.New("the push failed")
		}
		return nil
	},
}

// signalSync posts /sync to the daemon's control socket and returns what became
// of the push.
func signalSync(ctx context.Context, socket string) (maintenance.Receipt, error) {
	client := sockhttp.Client(socket, signalTimeout)
	defer client.CloseIdleConnections()
	receipt, err := sockhttp.Post[struct{}, maintenance.Receipt](ctx, client, "/sync", struct{}{})
	if err != nil {
		return receipt, fmt.Errorf("signalling the local daemon at %s: %w; check herald serve is running with the same --data-dir and that you run this as the herald user", socket, err)
	}
	return receipt, nil
}

func init() {
	signalCmd.GroupID = "daemon"
	rootCmd.AddCommand(signalCmd)
}
