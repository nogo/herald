package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPermissionsWithoutConfig(t *testing.T) {
	out, err := heraldProcess(t, "permissions", "--config", filepath.Join(t.TempDir(), "absent")).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Root helper") {
		t.Fatalf("permissions: %s (%v)", out, err)
	}
}

func TestDescribeKeys(t *testing.T) {
	for _, tc := range []struct{ name, data, want string }{
		{"managed", "# comment\n" + `restrict,command="/usr/local/lib/herald/git-access" ssh-ed25519 PRIVATE`, "1 key"},
		{"custom", "ssh-ed25519 PRIVATE", "review required"},
		{"legacy", `restrict,command="git-shell" ssh-ed25519 PRIVATE`, "review required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := describeKeys(strings.NewReader(tc.data)); !strings.Contains(got, tc.want) || strings.Contains(got, "PRIVATE") {
				t.Errorf("got %q, want %q without key", got, tc.want)
			}
		})
	}
}

func TestListenerAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "herald.service")
	for flag, want := range map[string]string{"": "enabled", " --no-http": "disabled"} {
		if err := os.WriteFile(path, []byte("ExecStart=/usr/local/bin/herald serve --data-dir /etc/herald"+flag+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := listenerAccess(path); !strings.HasPrefix(got, want) {
			t.Errorf("got %q want %q", got, want)
		}
	}
}
