package cmd

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nogo/herald/internal/secrets"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func (cli *application) addSecret(rootCmd *cobra.Command) {
	secretCmd := &cobra.Command{
		Use:   "secret",
		Short: "Manage encrypted secrets",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			cmd.Help()
		},
	}

	secretSetCmd := &cobra.Command{
		Use:   "set STACK/NAME",
		Short: "Set a secret via hidden prompt, standard input or generation",
		Long: `Set a secret in the encrypted store.

Use the hidden prompt or pipe the value directly from a credential manager.
  sudo herald secret set web/APP_TOKEN
  sudo herald secret set web/APP_TOKEN --generate base64 --length 48

Generation preserves existing keys unless you pass --force.`,
		Args: cobra.ExactArgs(1),
		RunE: cli.runSecretSet,
	}

	secretGetCmd := &cobra.Command{
		Use:   "get STACK/NAME",
		Short: "Print a secret",
		Args:  cobra.ExactArgs(1),
		RunE:  cli.runSecretGet,
	}

	secretListCmd := &cobra.Command{
		Use:   "list",
		Short: "List secrets",
		Args:  cobra.NoArgs,
		RunE:  cli.runSecretList,
	}

	secretImportCmd := &cobra.Command{
		Use:   "import STACK/NAME FILE",
		Short: "Import a file as a secret",
		Args:  cobra.ExactArgs(2),
		RunE:  cli.runSecretImport,
	}

	secretDeleteCmd := &cobra.Command{
		Use:   "delete STACK/NAME",
		Short: "Delete a secret",
		Args:  cobra.ExactArgs(1),
		RunE:  cli.runSecretDelete,
	}

	secretSetCmd.Flags().String("generate", "", "Generate a random value: base64, hex, or alphanumeric")
	secretSetCmd.Flags().Int("length", 32, "Generate 16–512 bytes for hex and base64, or characters for alphanumeric")
	secretSetCmd.Flags().Bool("force", false, "Overwrite the key if it already exists (with --generate)")
	secretCmd.AddCommand(secretSetCmd, secretGetCmd, secretListCmd, secretImportCmd, secretDeleteCmd)
	rootCmd.AddCommand(secretCmd)
}

func (cli *application) runSecretSet(cmd *cobra.Command, args []string) error {
	key := args[0]
	generate, _ := cmd.Flags().GetString("generate")
	length, _ := cmd.Flags().GetInt("length")
	force, _ := cmd.Flags().GetBool("force")

	store, err := openStore()
	if err != nil {
		return err
	}

	if generate != "" {
		if length < 16 || length > 512 {
			return fmt.Errorf("--length must be between 16 and 512, got %d", length)
		}
		value, err := secrets.Generate(generate, length)
		if err != nil {
			return err
		}
		if force {
			if err := store.Set(cmd.Context(), key, value); err != nil {
				return err
			}
		} else {
			written, err := store.SetIfAbsent(cmd.Context(), key, value)
			if err != nil {
				return err
			}
			if !written {
				return fmt.Errorf("secret %q already exists; pass --force to overwrite", key)
			}
		}
		changed(cmd, key, fmt.Sprintf("generated, %d characters of %s", len(value), generate))
		return nil
	}

	var value string
	if term.IsTerminal(int(os.Stdin.Fd())) {
		// Interactive: prompt with hidden input
		fmt.Fprintf(cmd.OutOrStdout(), "Value for %s, hidden while you type: ", key)
		pass, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(cmd.OutOrStdout()) // newline after hidden input
		if err != nil {
			return fmt.Errorf("reading input: %w", err)
		}
		value = string(pass)
		if value == "" {
			return fmt.Errorf("no value provided")
		}
	} else {
		// Piped stdin
		data, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return fmt.Errorf("reading from stdin: %w", err)
		}
		value = strings.TrimRight(string(data), "\n\r")
		if value == "" {
			return fmt.Errorf("no value provided")
		}
	}
	if err := store.Set(cmd.Context(), key, value); err != nil {
		return err
	}
	changed(cmd, key, "set")
	return nil
}

// changed reports a new value and how it reaches an app that already runs.
func changed(cmd *cobra.Command, key, how string) {
	stack, _, _ := strings.Cut(key, "/")
	fmt.Fprintf(cmd.OutOrStdout(), "  %s   %s\n  A running app gets it with sudo herald deploy %s\n", key, how, stack)
}

func (cli *application) runSecretGet(cmd *cobra.Command, args []string) error {
	store, err := openStore()
	if err != nil {
		return err
	}
	val, err := store.Get(cmd.Context(), args[0])
	if err != nil {
		return err
	}
	fmt.Fprint(cmd.OutOrStdout(), val)
	return nil
}

func (cli *application) runSecretList(cmd *cobra.Command, args []string) error {
	store, err := openStore()
	if err != nil {
		return err
	}
	keys, err := store.List()
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		// stderr: scripts read the key list from stdout.
		fmt.Fprintln(cmd.ErrOrStderr(), "no secrets yet, set one with sudo herald secret set STACK/NAME")
	}
	for _, k := range keys {
		fmt.Fprintln(cmd.OutOrStdout(), k)
	}
	return nil
}

func (cli *application) runSecretImport(cmd *cobra.Command, args []string) error {
	key, filePath := args[0], args[1]
	store, err := openStore()
	if err != nil {
		return err
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("cannot read file: %w", err)
	}
	if err := store.Set(cmd.Context(), key, string(data)); err != nil {
		return err
	}
	changed(cmd, key, fmt.Sprintf("imported from %s, %d bytes", filePath, len(data)))
	return nil
}

func (cli *application) runSecretDelete(cmd *cobra.Command, args []string) error {
	key := args[0]
	store, err := openStore()
	if err != nil {
		return err
	}
	if err := store.Delete(key); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "  %s   deleted\n", key)
	return nil
}
