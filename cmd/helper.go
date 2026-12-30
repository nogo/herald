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
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/helper"
	"github.com/nogo/herald/internal/secrets"
	"github.com/spf13/cobra"
)

type helperOptions struct{ helperDir, helperWorkerUser, helperSocket string }

func (cli *application) addHelper(rootCmd *cobra.Command) {
	opts := new(helperOptions)
	helperCmd := &cobra.Command{
		Use:   "helper",
		Short: "Run and manage the root helper that holds secrets and stack users",
		Long: `The helper is herald's root half. It holds the secret store and does what
needs root: it creates each Quadlet stack's own user, installs its units and
hands it its secrets. The herald worker reaches it over /run/herald/helper.sock
and cannot read or change secrets. A worker in the docker group, which is
root-equivalent anyway, may resolve the secrets of a Compose stack.

herald install sets it up as herald-helper.socket. Every subcommand runs
as root.`,
		Args: cobra.NoArgs,
		Run:  func(cmd *cobra.Command, args []string) { cmd.Help() },
	}

	helperServeCmd := &cobra.Command{
		Use:    "serve",
		Short:  "Serve the helper (run by herald-helper.service)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE:   func(cmd *cobra.Command, args []string) error { return cli.runHelperServe(cmd, args, opts) },
	}

	// helperRestoreEgressCmd applies the recorded egress firewall. nftables
	// forgets it on reboot; herald-helper.service runs this as ExecStartPre,
	// ordered before any user manager starts a stack's containers.
	helperRestoreEgressCmd := &cobra.Command{
		Use:    "restore-egress",
		Short:  "Apply the recorded egress firewall of Quadlet stacks",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE:   func(cmd *cobra.Command, args []string) error { return cli.runHelperRestoreEgress(cmd, args, opts) },
	}

	helperSealKeyCmd := &cobra.Command{
		Use:   "seal-key",
		Short: "Seal the helper's age key with systemd-creds",
		Long: `Encrypt the helper's age.key with systemd-creds into age.key.cred, bound to
this machine (TPM2 where present). The helper then reads only the sealed key.
Back the plaintext key up offline first, then delete it yourself.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return cli.runHelperSealKey(cmd, args, opts) },
	}

	helperCmd.PersistentFlags().StringVar(&opts.helperDir, "helper-dir", helper.DefaultDir, "Directory of the helper's store and state")
	helperCmd.PersistentFlags().StringVar(&opts.helperWorkerUser, "worker-user", "herald", "User the herald worker runs as")
	helperServeCmd.Flags().StringVar(&opts.helperSocket, "socket", helper.DefaultSocket, "Socket to listen on without socket activation")
	helperCmd.AddCommand(helperServeCmd, helperRestoreEgressCmd, helperSealKeyCmd,
		pinCommand("pin", "Refuse every change to a Quadlet, native or Podman stack", true),
		pinCommand("unpin", "Allow changes to a stack again", false))
	helperCmd.GroupID = "secrets"
	rootCmd.AddCommand(helperCmd)
}

func requireRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("run this as root, with sudo herald helper <command>")
	}
	return nil
}

// inDockerGroup reports whether u may use the Docker socket.
func inDockerGroup(u *user.User) bool {
	g, err := user.LookupGroup("docker")
	if err != nil {
		return false
	}
	ids, err := u.GroupIds()
	if err != nil {
		return false
	}
	return slices.Contains(ids, g.Gid)
}

func pinCommand(use, short string, pinned bool) *cobra.Command {
	return &cobra.Command{
		Use:   use + " <stack>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireRoot(); err != nil {
				return err
			}
			c, err := helper.Dial(helper.DefaultSocket)
			if err != nil {
				return err
			}
			if err := c.Pin(cmd.Context(), args[0], pinned); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s %sd\n", args[0], use)
			return nil
		},
	}
}

func (cli *application) runHelperServe(cmd *cobra.Command, args []string, opts *helperOptions) error {
	if err := requireRoot(); err != nil {
		return err
	}
	worker, err := user.Lookup(opts.helperWorkerUser)
	if err != nil {
		return fmt.Errorf("looking up the worker user %q: %w", opts.helperWorkerUser, err)
	}
	workerUID, err := strconv.Atoi(worker.Uid)
	if err != nil {
		return fmt.Errorf("worker uid %q: %w", worker.Uid, err)
	}
	store := secrets.NewStore(opts.helperDir)
	if err := store.Init(); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding the herald binary: %w", err)
	}
	logger := slog.Default()
	srv := &helper.Server{
		Store:           store,
		WorkerUID:       workerUID,
		WorkerHasDocker: func() bool { return inDockerGroup(worker) },
		Logger:          logger,
		Runtime: &helper.Runtime{
			QuadletDir: helper.DefaultQuadletDir,
			PinFile:    filepath.Join(opts.helperDir, "pinned"),
			NativeDir:  "/usr/local/lib/herald/native",
			CredDir:    filepath.Join(opts.helperDir, "creds"),
			UnitDir:    "/etc/systemd/system",
			HeraldBin:  self,
			EgressFile: filepath.Join(opts.helperDir, "egress.json"),
			ResolvConf: "/etc/resolv.conf",
			Store:      store,
			Logger:     logger,
			Settle:     helper.SettleTime,
		},
	}

	var ln net.Listener
	// systemd socket activation passes the socket as fd 3.
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) && os.Getenv("LISTEN_FDS") == "1" {
		ln, err = helper.Activated()
	} else {
		ln, err = helper.Listen(opts.helperSocket)
	}
	if err != nil {
		return err
	}
	hs := &http.Server{Handler: srv.Handler(), ConnContext: srv.ConnContext, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("helper server error", "error", err)
			stop()
		}
	}()
	logger.Info("herald helper ready", "store", opts.helperDir, "worker", opts.helperWorkerUser)
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return hs.Shutdown(shutdown)
}

func (cli *application) runHelperRestoreEgress(cmd *cobra.Command, args []string, opts *helperOptions) error {
	if err := requireRoot(); err != nil {
		return err
	}
	rt := &helper.Runtime{
		EgressFile: filepath.Join(opts.helperDir, "egress.json"),
		ResolvConf: "/etc/resolv.conf",
		Logger:     slog.Default(),
	}
	return rt.RestoreEgress(cmd.Context())
}

func (cli *application) runHelperSealKey(cmd *cobra.Command, args []string, opts *helperOptions) error {
	if err := requireRoot(); err != nil {
		return err
	}
	store := secrets.NewStore(opts.helperDir)
	plaintext, sealed := store.KeyState()
	if !plaintext {
		if sealed {
			fmt.Fprintf(cmd.OutOrStdout(), "age key is already sealed: %s\n", store.SealedKeyPath())
			return nil
		}
		return fmt.Errorf("no age key at %s; start herald-helper once to create it", store.KeyPath())
	}
	if err := store.Seal(cmd.Context()); err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	fmt.Fprintf(w, "sealed age key: %s (verified)\n", store.SealedKeyPath())
	fmt.Fprintf(w, "Back up %s offline, then delete it: shred -u %s\n", store.KeyPath(), store.KeyPath())
	return nil
}
