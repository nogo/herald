package cmd

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/spf13/cobra"
)

var signalCmd = &cobra.Command{
	Use:   "signal",
	Short: "Ask the local daemon to sync the server repo",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := signalSync(cmd.Context(), config.DataDir(dataDir).ControlSocket()); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "sync submitted")
		return nil
	},
}

// signalSync posts /sync to the daemon's control socket. It dials the socket
// directly, so the operator's proxy environment never applies.
func signalSync(ctx context.Context, socket string) error {
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
		Timeout:       5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	// The host part is ignored: DialContext always connects to the socket.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://herald/sync", nil)
	if err != nil {
		return fmt.Errorf("creating sync signal: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("signalling local daemon at %s: %w; check herald serve is running with the same --data-dir and that you run this as the herald user", socket, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if err != nil {
			return fmt.Errorf("reading sync signal response: %w", err)
		}
		return fmt.Errorf("sync signal rejected: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func init() {
	signalCmd.GroupID = "daemon"
	rootCmd.AddCommand(signalCmd)
}
