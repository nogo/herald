package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/secrets"
	"github.com/spf13/cobra"
)

func TestLoadConfigWithStoredTokenRequiresDeployDomain(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  name: pi\n  services_dir: /srv\n  acme_email: ops@example.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadConfigWithToken(cfgPath, dir); err != nil {
		t.Fatalf("without a stored token: %v", err)
	}

	store := secrets.NewStore(dir)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.Set("herald/github_token", "ghp_dummy"); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfigWithToken(cfgPath, dir)
	if err == nil || !strings.Contains(err.Error(), "server.deploy_domain") {
		t.Fatalf("with a stored token: err = %v, want one naming server.deploy_domain", err)
	}
}

// A command without an Args rule accepts any extra words and ignores them, so
// `herald deploy a b` would deploy a. Every runnable subcommand declares one.
func TestEveryCommandDeclaresItsArguments(t *testing.T) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.HasParent() && c.Runnable() && c.Args == nil && c.Name() != "help" && !strings.HasPrefix(c.CommandPath(), "herald completion") {
			t.Errorf("%s has no Args rule", c.CommandPath())
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
}

// Subcommands share names with top-level commands: `herald sync` runs without a
// config, `herald webhooks sync` reads it.
func TestConfigIsSkippedByPathNotByName(t *testing.T) {
	for command, want := range map[string]bool{
		"sync": true, "status": true, "doctor": true, "signal": true, "init": true, "version": true, "permissions": true,
		"auth status": true, "secret list": true, "helper serve": true,
		"webhooks sync": false, "webhooks list": false, "caddy status": false, "caddy start": false, "deploy": false,
	} {
		cmd, _, err := rootCmd.Find(strings.Fields(command))
		if err != nil {
			t.Fatal(err)
		}
		if got := shouldSkipConfig(cmd); got != want {
			t.Errorf("herald %s: skips the config = %v, want %v", command, got, want)
		}
	}
}

// The commands run in a child process, because a missing config was a panic.
func TestSubcommandsLoadTheConfig(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GITHUB_TOKEN", "")
	dir := t.TempDir()
	writeConfig(t, dir, validConfig)
	for command, want := range map[string]string{
		"caddy status":  "ACME email: ops@example.com",
		"webhooks sync": "GitHub token not configured",
	} {
		out, _ := heraldProcess(t, append(strings.Fields(command), "--data-dir", dir)...).CombinedOutput()
		if !strings.Contains(string(out), want) || strings.Contains(string(out), "panic") {
			t.Errorf("herald %s printed:\n%s\nwant %q", command, out, want)
		}
	}
}
