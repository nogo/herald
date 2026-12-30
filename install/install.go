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

//go:embed setup.sh units/*
var files embed.FS

func Run(ctx context.Context, args []string) error {
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] == "--help" {
		fmt.Println("herald install SERVER DOMAIN SSH_PUBLIC_KEY [--with-docker] [--webhook]\nFresh server only. Requires native Caddy and takes over its service configuration.")
		return nil
	}
	if os.Geteuid() != 0 {
		return errors.New("run herald install as root on a fresh host")
	}
	dir, err := os.MkdirTemp("", "herald-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.CopyFS(dir, files); err != nil {
		return err
	}
	c := exec.CommandContext(ctx, "/bin/sh", append([]string{filepath.Join(dir, "setup.sh"), binary}, args...)...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}
