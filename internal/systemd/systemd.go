// Package systemd runs commands against the herald user's own systemd
// manager, where rootless Quadlet units live. It knows nothing about stacks.
package systemd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// UserCommand builds a command that talks to the herald user's own systemd
// manager (systemctl --user, systemd-run --user, loginctl). It sets
// XDG_RUNTIME_DIR, which a system service does not have.
func UserCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(os.Getuid()))
	return cmd
}

// QuadletDir is the user's Quadlet search directory,
// ~/.config/containers/systemd, which Quadlet scans recursively. It reads
// XDG_CONFIG_HOME / HOME through os.UserConfigDir.
func QuadletDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("finding the user config dir: %w", err)
	}
	return filepath.Join(dir, "containers", "systemd"), nil
}
