// Package install bundles the service definitions with the same binary that
// will run them. The host provides accounts for Caddy and the chosen runtimes.
package install

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

//go:embed setup.sh upgrade.sh units/*
var files embed.FS

func Run(ctx context.Context, action string, args []string) error {
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	script := "setup.sh"
	if action == "upgrade" {
		if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
			fmt.Println("sudo ./herald upgrade\nRun the verified new binary on an existing Herald 6 host. Updates the binary and managed units.")
			return nil
		}
		if len(args) != 0 {
			return errors.New("usage: sudo ./herald upgrade")
		}
		script = "upgrade.sh"
	} else if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Println("herald install SERVER DOMAIN SSH_PUBLIC_KEY [--with-docker] [--webhook]\nherald install SERVER --local-approval SSH_PUBLIC_KEY [--with-docker]\nFresh Herald installation only. Domain mode takes over native Caddy. Local mode uses the operator terminal without HTTP.")
		return nil
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("run herald %s as root", action)
	}
	dir, err := os.MkdirTemp("", "herald-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.CopyFS(dir, files); err != nil {
		return err
	}
	c := exec.CommandContext(ctx, "/bin/sh", append([]string{filepath.Join(dir, script), binary}, args...)...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}
