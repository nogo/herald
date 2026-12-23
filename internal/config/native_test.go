package config_test

import (
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
)

func TestLoad_NativeStack(t *testing.T) {
	const head = `
server:
  name: test
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  anvil:
    runtime: native
`
	const sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	native := "    native:\n      url: https://example.com/anvil_linux_{arch}.tar.gz\n      sha256: " + sum + "\n"
	tests := []struct {
		name    string
		stack   string
		wantErr string // "" means valid
	}{
		{"minimal", native, ""},
		{"full", "    domain: anvil.example.com\n    upstream: host:8640\n" + native +
			"      binary: anvil\n      args: [--listen, 0.0.0.0:8640]\n      env: {LOG_LEVEL: info}\n      allow: [100.64.0.5, 10.0.0.0/8]\n      interfaces: [wt0]\n" +
			"    secrets:\n      - key: anvil/session\n        type: env\n        target: ANVIL_SESSION_SECRET\n      - key: anvil/token\n        type: credential\n        target: ANVIL_TOKEN\n        generate: hex\n", ""},
		{"no native block", "    domain: x.example.com\n    upstream: host:1\n", "needs a native: block"},
		{"http url", strings.Replace(native, "https", "http", 1), "https URL"},
		{"short sha", strings.Replace(native, sum, "abc", 1), "64 lowercase hex"},
		{"binary escapes", native + "      binary: ../../etc/passwd\n", "relative path inside the archive"},
		{"newline in arg", native + "      args: [\"a\\nExecStartPre=/bin/sh\"]\n", "control character"},
		{"newline in env", native + "      env: {A: \"x\\ny\"}\n", "values one line"},
		{"bad env name", native + "      env: {\"A B\": x}\n", "names are letters"},
		{"bad allow", native + "      allow: [example.com]\n", "not an IP address"},
		{"bad interface", native + "      interfaces: [\"a b\"]\n", "not an interface name"},
		{"domain without upstream", "    domain: anvil.example.com\n" + native, "needs upstream host:<port>"},
		{"foreign secret", native + "    secrets:\n      - key: budget/x\n        type: env\n        target: X\n", "must start with anvil/"},
		{"secret type", native + "    secrets:\n      - key: anvil/x\n        type: docker-secret\n        target: X\n", "type must be"},
		{"env target", native + "    secrets:\n      - key: anvil/x\n        type: env\n        target: \"a-b\"\n", "not an environment variable name"},
		{"duplicate target", native + "    secrets:\n      - key: anvil/x\n        type: env\n        target: X\n      - key: anvil/y\n        type: env\n        target: X\n", "used twice"},
		{"path source", "    path: stacks/anvil\n" + native, "remove repo and path"},
		{"compose key", native + "    override: \"x: 1\"\n", "override is not valid for runtime native"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadAll(writeTempConfig(t, head+tt.stack))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Load succeeded, want error containing %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestLoad_NativeBlockNeedsNativeRuntime(t *testing.T) {
	_, err := loadAll(writeTempConfig(t, `
server:
  name: test
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  wiki:
    path: stacks/wiki
    domain: wiki.example.com
    native:
      url: https://example.com/x
`))
	if err == nil || !strings.Contains(err.Error(), "only valid with runtime: native") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoad_HelperNameReserved(t *testing.T) {
	_, err := loadAll(writeTempConfig(t, `
server:
  name: test
  acme_email: ops@example.com
  services_dir: /opt
stacks:
  helper:
    path: stacks/helper
    domain: h.example.com
`))
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoad_Limits(t *testing.T) {
	const head = `
server:
  name: test
  acme_email: ops@example.com
  services_dir: /opt
stacks:
`
	for _, tt := range []struct{ name, stack, wantErr string }{
		{"quadlet", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    limits: {memory: 512M, tasks: 256}\n", ""},
		{"bad memory", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    limits: {memory: lots}\n", "limits.memory"},
		{"memory in bytes", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    limits: {memory: 512}\n", "at least 16M"},
		{"memory too small", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    limits: {memory: 15M}\n", "at least 16M"},
		{"memory 16M", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    limits: {memory: 16M}\n", ""},
		{"memory 1G", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    limits: {memory: 1G}\n", ""},
		{"tasks too low", "  mail:\n    path: stacks/mail\n    runtime: quadlet\n    limits: {tasks: 2}\n", "limits.tasks"},
		{"compose", "  wiki:\n    path: stacks/wiki\n    domain: w.example.com\n    limits: {memory: 1G}\n", "compose file sets its own"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadAll(writeTempConfig(t, head+tt.stack))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestIsAddrOrRange(t *testing.T) {
	for s, want := range map[string]bool{
		"10.0.0.5": true, "10.0.0.0/8": true, "fe80::1": true, "fd00::/8": true,
		"fe80::1%eth0": false, "fe80::1%x\nExecStartPre=+/bin/sh": false, "fe80::%x/64": false, "any": false, "": false,
	} {
		if got := config.IsAddrOrRange(s); got != want {
			t.Errorf("IsAddrOrRange(%q) = %v, want %v", s, got, want)
		}
	}
}
