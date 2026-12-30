package cmd

import (
	"os"
	"strings"
	"testing"
)

func TestRejectLegacySecretAccess(t *testing.T) {
	for _, args := range [][]string{{"helper", "migrate"}, {"helper", "seal-key"}, {"secret", "export"}, {"secret", "set", "app/key", "extra"}} {
		if err := heraldProcess(t, args...).Run(); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestHelperCommandsRequireRoot(t *testing.T) {
	if isRoot() {
		t.Skip("running as root")
	}
	for _, args := range [][]string{{"secret", "list"}, {"secret", "get", "web/token"}, {"helper", "pin", "x"}, {"helper", "serve"}} {
		out, err := heraldProcess(t, args...).CombinedOutput()
		if err == nil || !contains(out, "run this as root") {
			t.Errorf("%v: %v, %s; want a root refusal", args, err, out)
		}
	}
}

func isRoot() bool { return os.Geteuid() == 0 }

func contains(b []byte, s string) bool { return strings.Contains(string(b), s) }
