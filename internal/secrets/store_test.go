package secrets

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nogo/herald/internal/config"
)

// newStore puts a reversible systemd-creds on PATH. Its log holds every call.
func newStore(t *testing.T) (s *Store, log string) {
	t.Helper()
	bin := t.TempDir()
	log = filepath.Join(bin, "calls")
	script := "#!/bin/sh\necho \"$*\" >>'" + log + "'\ncase $1 in\nencrypt) printf CRED:; base64 -w0;;\ndecrypt) sed s/^CRED:// \"$2\" | base64 -d;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "systemd-creds"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return NewStore(t.TempDir()), log
}

func (s *Store) mustGet(t *testing.T, key string) string {
	t.Helper()
	value, err := s.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestStore_KeepsValuesExactly(t *testing.T) {
	s, _ := newStore(t)
	for name, value := range map[string]string{
		"quotes": `it's a "test"`, "lines": "a\nb\n", "unicode": "日本語", "backslash": `C:\x`, "empty": "", "nul": "a\x00b",
	} {
		for _, v := range []string{"old", value} {
			if err := s.Set(t.Context(), "web/"+name, v); err != nil {
				t.Fatal(err)
			}
		}
		if got := s.mustGet(t, "web/"+name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
}

// The host key moves to a new machine with the backup, a TPM does not. Without
// an embedded name, an app may load the secret under a name of its own.
func TestStore_EncryptsWithTheHostKeyOnly(t *testing.T) {
	s, log := newStore(t)
	if err := s.Set(t.Context(), "web/token", "s3cret"); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || string(calls) != "encrypt --with-key=host --name= - -\n" {
		t.Fatalf("calls: %v %s", err, calls)
	}
	path, _ := s.Path("web/token")
	for file, want := range map[string]os.FileMode{path: 0600, filepath.Dir(path): 0700, s.dir: 0700} {
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", file, err, info.Mode(), want)
		}
	}
}

// Root opens the path, and the worker may supply the key.
func TestStore_KeyNeverLeavesTheStore(t *testing.T) {
	s, log := newStore(t)
	for _, key := range []string{"", "web", "web/", "/web", "web/../db/token", "../web/token", "web/a/b", "web/.next-1", "web/..", "herald/token", "Web/token", "web/a b", "web/a\n"} {
		if _, err := s.Path(key); err == nil {
			t.Errorf("accepted path %q", key)
		}
		if s.Set(t.Context(), key, "x") == nil || s.Delete(key) == nil {
			t.Errorf("accepted %q", key)
		}
		if _, err := s.Get(t.Context(), key); err == nil {
			t.Errorf("read %q", key)
		}
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("an invalid key reached systemd-creds")
	}
}

func TestStore_ListAndDelete(t *testing.T) {
	s, _ := newStore(t)
	if keys, err := s.List(); err != nil || len(keys) != 0 {
		t.Fatalf("empty store: %v %v", keys, err)
	}
	for _, key := range []string{"web/b", "db/x", "web/a"} {
		if err := s.Set(t.Context(), key, "x"); err != nil {
			t.Fatal(err)
		}
	}
	// What a crash between write and rename leaves behind.
	if err := os.WriteFile(filepath.Join(s.dir, "web/.next-9"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("web/b"); err != nil {
		t.Fatal(err)
	}
	if keys, err := s.List(); err != nil || strings.Join(keys, " ") != "db/x web/a" {
		t.Fatalf("keys: %v %v", keys, err)
	}
	if err := s.Delete("web/b"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("second delete: %v", err)
	}
}

// A failed write must leave the old value and no rest.
func TestSet_FailureKeepsTheOldValue(t *testing.T) {
	s, _ := newStore(t)
	if err := s.Set(t.Context(), "web/token", "old"); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemd-creds"), []byte("#!/bin/sh\necho no host key >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", bin+":"+path)
	if err := s.Set(t.Context(), "web/token", "new"); err == nil || !strings.Contains(err.Error(), "no host key") {
		t.Fatalf("err = %v, want the cause", err)
	}
	t.Setenv("PATH", path)
	if got := s.mustGet(t, "web/token"); got != "old" {
		t.Fatalf("value = %q", got)
	}
}

func TestSetIfAbsent_OneWriterWins(t *testing.T) {
	s, _ := newStore(t)
	var wg sync.WaitGroup
	var mu sync.Mutex // guards winners
	var winners []string
	for _, value := range []string{"a", "b", "c", "d", "e", "f"} {
		wg.Go(func() {
			written, err := s.SetIfAbsent(t.Context(), "web/token", value)
			if err != nil {
				t.Error(err)
			}
			if written {
				mu.Lock()
				defer mu.Unlock()
				winners = append(winners, value)
			}
		})
	}
	wg.Wait()
	if len(winners) != 1 || s.mustGet(t, "web/token") != winners[0] {
		t.Fatalf("winners %v, stored %q", winners, s.mustGet(t, "web/token"))
	}
}

func TestValues_GeneratesOnceAndNamesWhatIsMissing(t *testing.T) {
	s, _ := newStore(t)
	refs := []config.SecretRef{{Key: "web/session", Target: "APP_SESSION", Generate: "hex", Length: 16}}
	first, err := s.Values(t.Context(), refs)
	if err != nil || len(first["APP_SESSION"]) != 32 {
		t.Fatalf("generated: %v %v", first, err)
	}
	second, err := s.Values(t.Context(), refs)
	if err != nil || second["APP_SESSION"] != first["APP_SESSION"] {
		t.Fatalf("changed a generated value: %v %v", second, err)
	}
	refs = append(refs, config.SecretRef{Key: "web/token", Target: "APP_TOKEN"})
	if _, err := s.Values(t.Context(), refs); err == nil || !strings.Contains(err.Error(), "herald secret set web/token") {
		t.Fatalf("err = %v, want the command that fixes it", err)
	}
}

func TestGenerate(t *testing.T) {
	for _, c := range []struct {
		encoding  string
		n, length int
	}{{"hex", 16, 32}, {"hex", 0, 64}, {"base64", 48, 64}, {"alphanumeric", 40, 40}, {"alphanumeric", 1, 16}} {
		a, err := Generate(c.encoding, c.n)
		b, _ := Generate(c.encoding, c.n)
		if err != nil || len(a) != c.length || a == b {
			t.Errorf("%s %d: %q %q %v, want %d characters", c.encoding, c.n, a, b, err, c.length)
		}
	}
	if _, err := Generate("rot13", 32); err == nil {
		t.Error("accepted an unknown encoding")
	}
}
