package secrets

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// installFakeCreds puts a fake systemd-creds on PATH. It logs each call's
// argv to the returned file. encrypt stores stdin behind a marker; decrypt
// strips it and prints the rest. HERALD_TEST_CREDS_FAIL=1 makes decrypt fail,
// HERALD_TEST_CREDS_CORRUPT=1 makes it print something else.
func installFakeCreds(t *testing.T) (argvLog string) {
	t.Helper()
	bin := t.TempDir()
	argvLog = filepath.Join(bin, "argv.log")
	script := `#!/bin/sh
echo "$*" >> "` + argvLog + `"
cmd=$1; shift
for a; do last2=$prev; prev=$a; done
case "$cmd" in
encrypt)
	{ printf 'FAKECRED:'; cat; } > "$prev" ;;
decrypt)
	[ "$HERALD_TEST_CREDS_FAIL" = "1" ] && { echo "fake decrypt failure" >&2; exit 1; }
	[ "$HERALD_TEST_CREDS_CORRUPT" = "1" ] && { echo "AGE-SECRET-KEY-OTHER"; exit 0; }
	sed 's/^FAKECRED://' "$last2" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "systemd-creds"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argvLog
}

func readKey(t *testing.T, s *Store) string {
	t.Helper()
	data, err := os.ReadFile(s.KeyPath())
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func TestSeal_StoreKeepsWorkingFromSealedKey(t *testing.T) {
	argvLog := installFakeCreds(t)
	s := initedStore(t)
	if err := s.Set("app/pw", "hunter2"); err != nil {
		t.Fatal(err)
	}
	key := readKey(t, s)

	if err := s.Seal(context.Background()); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if plaintext, sealed := s.KeyState(); !plaintext || !sealed {
		t.Errorf("KeyState = %v, %v; want both: Seal never deletes age.key", plaintext, sealed)
	}
	if info, err := os.Stat(s.SealedKeyPath()); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("sealed key stat = %v, %v; want mode 0600", info, err)
	}

	// The operator removes the plaintext; the store reads the sealed key.
	if err := os.Remove(s.KeyPath()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get("app/pw"); err != nil || got != "hunter2" {
		t.Fatalf("Get after removing plaintext = %q, %v; want hunter2", got, err)
	}

	log, _ := os.ReadFile(argvLog)
	if !strings.Contains(string(log), "decrypt --user --name=age.key") {
		t.Errorf("no user-scoped decrypt in argv log:\n%s", log)
	}
	if strings.Contains(string(log), key) {
		t.Errorf("the age key appeared in argv:\n%s", log)
	}
}

// A new key beside a sealed one would encrypt nothing old and orphan secrets.age.
func TestInit_DoesNotGenerateWhenOnlySealedKeyExists(t *testing.T) {
	installFakeCreds(t)
	s := initedStore(t)
	if err := s.Seal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.KeyPath()); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if plaintext, _ := s.KeyState(); plaintext {
		t.Error("Init generated a new age.key next to the sealed one")
	}
}

func TestSeal_RefusesWhenRoundTripDiffers(t *testing.T) {
	installFakeCreds(t)
	t.Setenv("HERALD_TEST_CREDS_CORRUPT", "1")
	s := initedStore(t)

	if err := s.Seal(context.Background()); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("Seal error = %v, want a round-trip mismatch", err)
	}
	if _, sealed := s.KeyState(); sealed {
		t.Error("a credential that failed verification was installed")
	}
	if _, err := os.Stat(s.SealedKeyPath() + ".tmp"); err == nil {
		t.Error("temp credential left behind")
	}
}

// Once sealed, a failing decrypt is an error even with the plaintext present.
func TestLoadIdentity_SealedDecryptFailureDoesNotFallBack(t *testing.T) {
	installFakeCreds(t)
	s := initedStore(t)
	if err := s.Set("k", "v"); err != nil {
		t.Fatal(err)
	}
	if err := s.Seal(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERALD_TEST_CREDS_FAIL", "1")
	if _, err := s.Get("k"); err == nil || !strings.Contains(err.Error(), "decrypting sealed age key") {
		t.Fatalf("Get error = %v, want the decrypt failure", err)
	}
}
