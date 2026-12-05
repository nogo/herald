package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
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
	"golang.org/x/term"
)

var (
	helperDir        string
	helperDaemonUser string
	helperSocket     string
)

var helperCmd = &cobra.Command{
	Use:   "helper",
	Short: "Run and manage the root helper that holds secrets and stack users",
	Long: `The helper is herald's root half. It holds the secret store and does what
needs root: it creates each Quadlet stack's own user, installs its units and
hands it its secrets. The herald daemon reaches it over /run/herald/helper.sock
and may read only its own herald/* secrets, never a stack's (unless the herald
user is in the docker group, which is root-equivalent anyway).

scripts/install.sh sets it up as herald-helper.socket. Every subcommand runs
as root.`,
	Args: cobra.NoArgs,
	Run:  func(cmd *cobra.Command, args []string) { cmd.Help() },
}

func requireRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("run this as root, with sudo herald helper <command>")
	}
	return nil
}

var helperServeCmd = &cobra.Command{
	Use:    "serve",
	Short:  "Serve the helper (run by herald-helper.service)",
	Args:   cobra.NoArgs,
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireRoot(); err != nil {
			return err
		}
		daemon, err := user.Lookup(helperDaemonUser)
		if err != nil {
			return fmt.Errorf("looking up the daemon user %q: %w", helperDaemonUser, err)
		}
		daemonUID, err := strconv.Atoi(daemon.Uid)
		if err != nil {
			return fmt.Errorf("daemon uid %q: %w", daemon.Uid, err)
		}
		store := secrets.NewSystemStore(helperDir)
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
			DaemonUID:       daemonUID,
			DaemonHasDocker: func() bool { return inDockerGroup(daemon) },
			Logger:          logger,
			Runtime: &helper.Runtime{
				QuadletUsersDir: helper.DefaultQuadletUsersDir,
				StackHomeDir:    "/var/lib/herald-stacks",
				SubUIDFile:      "/etc/subuid",
				SubGIDFile:      "/etc/subgid",
				PinFile:         filepath.Join(helperDir, "pinned"),
				NativeDir:       "/usr/local/lib/herald/native",
				CredDir:         filepath.Join(helperDir, "creds"),
				UnitDir:         "/etc/systemd/system",
				HeraldBin:       self,
				EgressFile:      filepath.Join(helperDir, "egress.json"),
				ResolvConf:      "/etc/resolv.conf",
				Store:           store,
				Logger:          logger,
			},
		}

		var ln net.Listener
		// systemd socket activation passes the socket as fd 3.
		if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) && os.Getenv("LISTEN_FDS") == "1" {
			ln, err = helper.Activated()
		} else {
			ln, err = helper.Listen(helperSocket)
		}
		if err != nil {
			return err
		}
		hs := &http.Server{Handler: srv.Handler(), ConnContext: srv.ConnContext, ReadHeaderTimeout: 10 * time.Second}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		go func() {
			if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("helper server error", "error", err)
				stop()
			}
		}()
		logger.Info("herald helper ready", "store", helperDir, "daemon", helperDaemonUser)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return hs.Shutdown(shutdown)
	},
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

// helperRestoreEgressCmd applies the recorded egress firewall. nftables
// forgets it on reboot; herald-helper.service runs this as ExecStartPre,
// ordered before any user manager starts a stack's containers.
var helperRestoreEgressCmd = &cobra.Command{
	Use:    "restore-egress",
	Short:  "Apply the recorded egress firewall of Quadlet stacks",
	Args:   cobra.NoArgs,
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireRoot(); err != nil {
			return err
		}
		rt := &helper.Runtime{
			EgressFile: filepath.Join(helperDir, "egress.json"),
			ResolvConf: "/etc/resolv.conf",
			Logger:     slog.Default(),
		}
		return rt.RestoreEgress(cmd.Context())
	},
}

var helperMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Move the herald user's secret store into the helper",
	Long: `Copy every secret from the herald user's store in the data dir into the
helper's store, verify the copy, then move the old store files into a
root-only directory, so the herald user can no longer read them. Nothing is
deleted: back the moved files up offline, then remove them yourself.

Run it once after the helper is installed:

  sudo herald helper migrate`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireRoot(); err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		old := secrets.NewStore(dataDir)
		oldPlain, oldSealed := old.KeyState()
		if !oldPlain && !oldSealed {
			fmt.Fprintf(w, "no store to migrate in %s\n", dataDir)
			return nil
		}
		values, err := exportAsDaemon(cmd.Context())
		if err != nil {
			return err
		}
		store := secrets.NewSystemStore(helperDir)
		if err := store.Init(); err != nil {
			return err
		}
		for _, k := range slices.Sorted(maps.Keys(values)) {
			if have, err := store.Get(k); err == nil && have != values[k] {
				return fmt.Errorf("%q differs between the two stores; nothing moved. Delete one of them (sudo herald secret delete %s) and run again", k, k)
			}
			if err := store.Set(k, values[k]); err != nil {
				return err
			}
			if got, err := store.Get(k); err != nil || got != values[k] {
				return fmt.Errorf("verifying %q in the helper store: %v; nothing moved", k, err)
			}
		}
		// A sealed store stays sealed: seal the helper's key before the old
		// store leaves, so a disk image never holds the secrets unprotected.
		if newPlain, newSealed := store.KeyState(); oldSealed && newPlain && !newSealed {
			if err := store.Seal(cmd.Context()); err != nil {
				return fmt.Errorf("the old key was sealed, so the new one must be: %w; nothing moved", err)
			}
			fmt.Fprintf(w, "sealed the helper's key: %s; back up %s offline, then delete it: shred -u %s\n",
				store.SealedKeyPath(), store.KeyPath(), store.KeyPath())
		}
		moved, err := retireStore(dataDir, helperDir)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "moved %d secrets into the helper store (%s)\n", len(values), helperDir)
		fmt.Fprintf(w, "the old store is now root-only in %s: back it up offline, then remove it\n", moved)
		fmt.Fprintln(w, "restart the daemon so it reads its secrets from the helper: sudo systemctl restart herald")
		return nil
	},
}

// exportAsDaemon reads the old store as the herald user: its key may be
// sealed for that user, which root cannot unseal. The values travel over a
// pipe, never through a file or argv.
func exportAsDaemon(ctx context.Context) (map[string]string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("finding the herald binary: %w", err)
	}
	cmd := exec.CommandContext(ctx, "runuser", "-u", helperDaemonUser, "--", self, "secret", "export", "--data-dir", dataDir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("reading the old store as %s: %w: %s", helperDaemonUser, err, bytes.TrimSpace(stderr.Bytes()))
	}
	values := map[string]string{}
	if err := json.Unmarshal(stdout.Bytes(), &values); err != nil {
		return nil, fmt.Errorf("decoding the old store: %w", err)
	}
	return values, nil
}

// retireStore moves the old store's files into a root-only directory under
// the helper's, and returns it.
func retireStore(from, helperDir string) (string, error) {
	dst := filepath.Join(helperDir, "retired-"+time.Now().UTC().Format("20060102T150405Z"))
	if err := os.MkdirAll(dst, 0700); err != nil {
		return "", fmt.Errorf("creating %s: %w", dst, err)
	}
	for _, f := range []string{"secrets.age", "age.key", "age.key.cred", "secrets.age.lock"} {
		src := filepath.Join(from, f)
		if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.Rename(src, filepath.Join(dst, f)); err != nil {
			return "", fmt.Errorf("moving %s: %w", src, err)
		}
		if err := os.Chown(filepath.Join(dst, f), 0, 0); err != nil {
			return "", fmt.Errorf("making %s root-only: %w", f, err)
		}
	}
	return dst, nil
}

var helperSealKeyCmd = &cobra.Command{
	Use:   "seal-key",
	Short: "Seal the helper's age key with systemd-creds",
	Long: `Encrypt the helper's age.key with systemd-creds into age.key.cred, bound to
this machine (TPM2 where present). The helper then reads only the sealed key.
Back the plaintext key up offline first, then delete it yourself.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		if err := requireRoot(); err != nil {
			return err
		}
		store := secrets.NewSystemStore(helperDir)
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
	},
}

func pinCommand(use, short string, pinned bool) *cobra.Command {
	return &cobra.Command{
		Use:   use + " <stack>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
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

// secretExportCmd prints the local store as JSON for `herald helper migrate`.
var secretExportCmd = &cobra.Command{
	Use:    "export",
	Short:  "Print the local store as JSON (used by herald helper migrate)",
	Args:   cobra.NoArgs,
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		// Every value at once: never onto a screen.
		if f, ok := cmd.OutOrStdout().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			return errors.New("refusing to print every secret to a terminal; pipe the output")
		}
		values, err := secrets.NewStore(dataDir).Export()
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(values)
	},
}

func init() {
	helperCmd.PersistentFlags().StringVar(&helperDir, "helper-dir", helper.DefaultDir, "Directory of the helper's store and state")
	helperCmd.PersistentFlags().StringVar(&helperDaemonUser, "daemon-user", "herald", "User the herald daemon runs as")
	helperServeCmd.Flags().StringVar(&helperSocket, "socket", helper.DefaultSocket, "Socket to listen on without socket activation")
	helperCmd.AddCommand(helperServeCmd, helperRestoreEgressCmd, helperMigrateCmd, helperSealKeyCmd,
		pinCommand("pin", "Let only root deploy a stack", true),
		pinCommand("unpin", "Let the daemon deploy a stack again", false))
	helperCmd.GroupID = "secrets"
	rootCmd.AddCommand(helperCmd)
	secretCmd.AddCommand(secretExportCmd)
}
