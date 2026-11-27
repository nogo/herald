package bootstrap

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
)

// onlyOnPath makes a fresh directory with the given scripts the whole PATH, so
// every binary not listed (docker, ss) is absent.
func onlyOnPath(t *testing.T, scripts map[string]string) string {
	t.Helper()
	bin := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	return bin
}

// A server without Docker passes the prerequisites: Docker is needed only for
// compose stacks, which init cannot know about before it clones the config.
func TestCheckPrerequisites_WithoutDocker(t *testing.T) {
	onlyOnPath(t, map[string]string{"git": "echo git version 2.50.0"})
	var out bytes.Buffer
	if err := CheckPrerequisites(context.Background(), &out, t.TempDir()); err != nil {
		t.Fatalf("CheckPrerequisites without docker: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "not found (needed only for compose stacks)") {
		t.Errorf("output does not explain the missing Docker:\n%s", out.String())
	}
}

// Ports in use (a mail server holding 443) do not stop the prerequisites.
func TestCheckPrerequisites_PortsInUseIsNotFatal(t *testing.T) {
	onlyOnPath(t, map[string]string{
		"git": "echo git version 2.50.0",
		"ss":  "echo 'LISTEN 0 4096 0.0.0.0:443 0.0.0.0:*'",
	})
	var out bytes.Buffer
	if err := CheckPrerequisites(context.Background(), &out, t.TempDir()); err != nil {
		t.Fatalf("CheckPrerequisites with 443 in use: %v", err)
	}
	if !strings.Contains(out.String(), "in use (Caddy needs them") {
		t.Errorf("output does not report the ports:\n%s", out.String())
	}
}

// Without any domain, init starts no Caddy and runs neither docker nor podman.
func TestStartCaddy_NotNeededWithoutDomains(t *testing.T) {
	bin := onlyOnPath(t, map[string]string{
		"docker": "touch \"$(dirname \"$0\")/ran\"",
		"podman": "touch \"$(dirname \"$0\")/ran\"",
	})
	cfg := &config.Config{Stacks: map[string]config.Stack{"stalwart": {Path: "stacks/stalwart", Runtime: config.RuntimeQuadlet}}}
	var out bytes.Buffer
	if err := startCaddy(context.Background(), &out, cfg, config.DefaultPort); err != nil {
		t.Fatalf("startCaddy: %v", err)
	}
	if !strings.Contains(out.String(), "Caddy: not needed (no domains)") {
		t.Errorf("output = %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(bin, "ran")); err == nil {
		t.Error("a container runtime ran although no Caddy is needed")
	}
}
