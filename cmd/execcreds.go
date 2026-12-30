package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"
)

func (cli *application) addExecCreds(rootCmd *cobra.Command) {
	var execCredsEnv []string

	// execCredsCmd starts a native stack's binary with some of its systemd
	// credentials as environment variables. systemd hands a service its secrets
	// only as files in $CREDENTIALS_DIRECTORY; many apps read environment
	// variables instead. The helper writes it into the unit's ExecStart.
	execCredsCmd := &cobra.Command{
		Use:    "exec-creds --env NAME... -- <binary> [args...]",
		Short:  "Run a binary with systemd credentials as environment variables",
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := os.Getenv("CREDENTIALS_DIRECTORY")
			if dir == "" {
				return errors.New("CREDENTIALS_DIRECTORY is not set; exec-creds runs inside a systemd service with LoadCredential")
			}
			env := os.Environ()
			for _, name := range execCredsEnv {
				value, err := os.ReadFile(filepath.Join(dir, filepath.Base(name)))
				if err != nil {
					return fmt.Errorf("reading credential %s: %w", name, err)
				}
				env = append(env, name+"="+string(value))
			}
			bin, err := exec.LookPath(args[0])
			if err != nil {
				return fmt.Errorf("finding %s: %w", args[0], err)
			}
			// Replace this process: the service's main PID becomes the binary.
			return syscall.Exec(bin, args, env)
		},
	}

	execCredsCmd.Flags().StringArrayVar(&execCredsEnv, "env", nil, "Credential to export as the environment variable of the same name (repeatable)")
	rootCmd.AddCommand(execCredsCmd)
}
