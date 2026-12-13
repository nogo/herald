package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nogo/herald/internal/helper"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use: "permissions", GroupID: "setup", Short: "Show installed access and what it permits, without reading secrets",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			w := cmd.OutOrStdout()
			fmt.Fprintln(w, "Installed access (standard paths, excludes systemd overrides and external SSH policies)")
			u, err := user.Lookup("herald")
			if err != nil {
				fmt.Fprintln(w, "Account        herald unavailable. Docker and SSH access unknown.")
			} else {
				fmt.Fprintln(w, "Account        herald runs deployments and owns the server configuration")
				if inDockerGroup(u) {
					fmt.Fprintln(w, "Docker group   YES. Compose can control the host as root. The helper releases all stack secrets.")
				} else {
					fmt.Fprintln(w, "Docker group   No membership detected. The helper restricts direct reads to herald/* secrets.")
				}
				fmt.Fprintln(w, "SSH keys      ", sshAccess(u.HomeDir))
			}
			fmt.Fprintln(w, "Daemon HTTP   ", listenerAccess("/etc/systemd/system/herald.service"))
			fmt.Fprintln(w, "Root helper   ", installedPath(helper.DefaultSocket), "(socket for stack users, firewall, secrets and unpinned deployments)")
			fmt.Fprintln(w, "Linger        ", installedPath("/var/lib/systemd/linger/herald"), "(start user services at boot for Caddy)")
			if data, err := os.ReadFile("/proc/sys/net/ipv4/ip_unprivileged_port_start"); err == nil {
				fmt.Fprintf(w, "Host ports     All users can bind from port %s (Caddy uses 80 and 443)\n", strings.TrimSpace(string(data)))
			}
			return nil
		},
	})
}

func installedPath(path string) string {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "absent"
	}
	if err != nil {
		return "unknown"
	}
	return "present"
}

func listenerAccess(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "unknown (service unit unavailable)"
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "ExecStart=/usr/local/bin/herald serve ") {
			for _, arg := range strings.Fields(line) {
				if arg == "--no-http" {
					return "disabled. Local control socket only."
				}
			}
			return "enabled for webhooks, health and status. Exposure depends on server.bind and firewall."
		}
	}
	return "unknown (custom service)"
}

// Only report the installer's exact key restriction. A writable parent lets
// the account replace authorized_keys even if the file itself belongs to root.
func sshAccess(home string) string {
	dir := filepath.Join(home, ".ssh")
	keys := filepath.Join(dir, "authorized_keys")
	for _, path := range []string{home, dir, keys} {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "no authorized_keys file"
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "unknown. Check the SSH path as root."
		}
		if info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return "review required. The account or another user may change SSH access."
		}
		if path == keys && !info.Mode().IsRegular() {
			return "unknown. Unexpected key file type."
		}
	}
	f, err := os.Open(keys)
	if err != nil {
		return "unknown. Cannot read authorized_keys."
	}
	defer f.Close()
	return describeKeys(f)
}

func describeKeys(r io.Reader) string {
	count := 0
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, `restrict,command="/usr/local/lib/herald/git-access" `) {
			return "review required. Legacy or custom key permissions."
		}
		count++
	}
	if scanner.Err() != nil {
		return "unknown. Cannot parse authorized_keys."
	}
	return fmt.Sprintf("%d key(s) configured for fetch and push to /etc/herald/server.git", count)
}
