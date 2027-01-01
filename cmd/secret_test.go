package cmd

import (
	"strings"
	"testing"
)

func TestSecretSet_LengthUnits(t *testing.T) {
	out, err := heraldProcess(t, "secret", "set", "--help").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "bytes for hex and base64") || !strings.Contains(string(out), "characters for alphanumeric") {
		t.Fatalf("length units: %v\n%s", err, out)
	}
}
