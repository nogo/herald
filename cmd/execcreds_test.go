package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecCreds_ExportsCredentialsAndExecs(t *testing.T) {
	creds := t.TempDir()
	if err := os.WriteFile(filepath.Join(creds, "ANVIL_SESSION_SECRET"), []byte("s3cret"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := heraldProcess(t, "exec-creds", "--env", "ANVIL_SESSION_SECRET", "--", "sh", "-c", `printf '%s|%s' "$ANVIL_SESSION_SECRET" "$1"`, "sh", "arg")
	cmd.Env = append(cmd.Env, "CREDENTIALS_DIRECTORY="+creds)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("exec-creds: %v: %s", err, out)
	}
	if !strings.HasSuffix(string(out), "s3cret|arg") {
		t.Fatalf("output = %q, want the credential and the argument", out)
	}
}

func TestExecCreds_MissingCredentialFails(t *testing.T) {
	cmd := heraldProcess(t, "exec-creds", "--env", "NOPE", "--", "true")
	cmd.Env = append(cmd.Env, "CREDENTIALS_DIRECTORY="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "reading credential NOPE") {
		t.Fatalf("err = %v, %s", err, out)
	}
}
