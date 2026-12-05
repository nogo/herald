package cmd

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/secrets"
)

// herald helper migrate reads the old store through `secret export` run as
// the herald user; the export must carry every key and value as JSON.
func TestSecretExport(t *testing.T) {
	dir := t.TempDir()
	store := secrets.NewStore(dir)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"herald/github_token": "gh", "budget/session": "line1\nline2"}
	for k, v := range want {
		if err := store.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	out, err := heraldProcess(t, "secret", "export", "--data-dir", dir).Output()
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decoding %q: %v", out, err)
	}
	if len(got) != len(want) || got["budget/session"] != want["budget/session"] || got["herald/github_token"] != "gh" {
		t.Fatalf("export = %v, want %v", got, want)
	}
}

func TestHelperCommandsRequireRoot(t *testing.T) {
	if isRoot() {
		t.Skip("running as root")
	}
	for _, args := range [][]string{{"helper", "migrate"}, {"helper", "seal-key"}, {"helper", "pin", "x"}, {"helper", "serve"}} {
		out, err := heraldProcess(t, args...).CombinedOutput()
		if err == nil || !contains(out, "run this as root") {
			t.Errorf("%v: %v, %s; want a root refusal", args, err, out)
		}
	}
}

func isRoot() bool { return os.Geteuid() == 0 }

func contains(b []byte, s string) bool { return strings.Contains(string(b), s) }
