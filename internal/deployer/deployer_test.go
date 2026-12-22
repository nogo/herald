package deployer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
)

func TestResolveComposePath(t *testing.T) {
	t.Run("absolute path returned as-is", func(t *testing.T) {
		abs := "/absolute/compose.yml"
		got := resolveComposePath(abs, "/repodir")
		if got != abs {
			t.Errorf("got %q, want %q", got, abs)
		}
	})
	t.Run("relative path joined with repoDir", func(t *testing.T) {
		got := resolveComposePath("docker/compose.yml", "/repodir")
		want := "/repodir/docker/compose.yml"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("filename resolved against repoDir", func(t *testing.T) {
		got := resolveComposePath("compose.yml", "/repodir")
		want := "/repodir/compose.yml"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

// TestGenerateOverride_EnvFile verifies the deploy dir's .env reaches the
// routed service as an env_file.
func TestGenerateOverride_EnvFile(t *testing.T) {
	t.Run("env_file includes deployDir/.env", func(t *testing.T) {
		dir := t.TempDir()
		envPath := filepath.Join(dir, ".env")
		data, err := GenerateOverride(OverrideParams{
			DeployDir:    dir,
			StackName:    "myapp",
			Domain:       "myapp.example.com",
			ComposeFile:  writeTestCompose(t, dir, "services:\n  app:\n    expose: [\"3000\"]\n"),
			EnvFilePaths: []string{envPath},
			InternalNet:  "herald-myapp-internal",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), envPath) {
			t.Errorf("expected %s in override:\n%s", envPath, data)
		}
	})
}

func TestRunPostDeployHook(t *testing.T) {
	t.Run("executes script with correct env vars", func(t *testing.T) {
		dataDir := t.TempDir()
		serverRepo := filepath.Join(dataDir, "repo")
		os.MkdirAll(serverRepo, 0755)

		outFile := filepath.Join(dataDir, "hook_output.txt")
		script := "#!/bin/bash\n" +
			`printf 'STACK_NAME=%s\n' "$STACK_NAME" > ` + outFile + "\n" +
			`printf 'STACK_DIR=%s\n' "$STACK_DIR" >> ` + outFile + "\n" +
			`printf 'STACK_DOMAIN=%s\n' "$STACK_DOMAIN" >> ` + outFile + "\n" +
			`printf 'COMPOSE_FILE=%s\n' "$COMPOSE_FILE" >> ` + outFile + "\n" +
			`printf 'COMPOSE_OVERRIDE_FILE=%s\n' "$COMPOSE_OVERRIDE_FILE" >> ` + outFile + "\n"

		os.WriteFile(filepath.Join(serverRepo, "hook.sh"), []byte(script), 0755)

		deployDir := t.TempDir()
		composeFile := filepath.Join(deployDir, "repo", "compose.yml")

		d := &Deployer{
			Config:  config.NewLive(&config.Config{Server: config.Server{ServicesDir: t.TempDir()}}),
			Logger:  discardLogger(),
			DataDir: dataDir,
		}

		stack := config.Stack{
			Repo:         "owner/myapp",
			Branch:       "main",
			Domain:       "myapp.example.com",
			UpdateScript: "hook.sh",
		}

		if err := d.runPostDeployHook(context.Background(), "myapp", stack, deployDir, composeFile); err != nil {
			t.Fatalf("runPostDeployHook: %v", err)
		}

		data, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("reading hook output: %v", err)
		}
		content := string(data)

		checks := map[string]string{
			"STACK_NAME":            "myapp",
			"STACK_DIR":             deployDir,
			"STACK_DOMAIN":          "myapp.example.com",
			"COMPOSE_FILE":          composeFile,
			"COMPOSE_OVERRIDE_FILE": filepath.Join(deployDir, "compose.override.yml"),
		}
		for k, v := range checks {
			want := k + "=" + v
			if !strings.Contains(content, want) {
				t.Errorf("hook output missing %q:\n%s", want, content)
			}
		}
	})

	t.Run("missing script returns error", func(t *testing.T) {
		dataDir := t.TempDir()
		os.MkdirAll(filepath.Join(dataDir, "repo"), 0755)

		d := &Deployer{
			Config:  config.NewLive(&config.Config{Server: config.Server{ServicesDir: t.TempDir()}}),
			Logger:  discardLogger(),
			DataDir: dataDir,
		}
		stack := config.Stack{Domain: "x.example.com", UpdateScript: "nonexistent.sh"}

		err := d.runPostDeployHook(context.Background(), "myapp", stack, t.TempDir(), "compose.yml")
		if err == nil {
			t.Error("expected error for missing update script")
		}
		if !strings.Contains(err.Error(), "not found") {
			t.Errorf("error should mention 'not found', got: %v", err)
		}
	})
}

func TestDown_StackNotFound(t *testing.T) {
	d := &Deployer{
		Config: config.NewLive(&config.Config{
			Server: config.Server{ServicesDir: t.TempDir()},
			Stacks: map[string]config.Stack{},
		}),
		Logger: discardLogger(),
	}
	err := d.Down(context.Background(), "nonexistent", false)
	if err == nil {
		t.Fatal("expected error for unknown stack")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("unexpected error: %v", err)
	}
}
