package config

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Limits caps a stack's resources. Memory is a systemd size such as 512M or
// 2G; Tasks the number of processes and threads.
type Limits struct {
	Memory string `yaml:"memory,omitempty" json:"memory,omitzero"`
	Tasks  int    `yaml:"tasks,omitempty"  json:"tasks,omitzero"`
}

// Default limits, applied by the helper when a stack sets none.
const (
	DefaultMemoryLimit = "2G"
	DefaultTasksLimit  = 1024
)

var memoryRe = regexp.MustCompile(`^([1-9][0-9]*)([KMGT]?)$`)

// minMemory is the smallest count per suffix that reaches 16M, so a typo such
// as "512" (bytes) cannot start a stack that its own cap kills at once.
var minMemory = map[string]int{"": 16 << 20, "K": 16 << 10, "M": 16, "G": 1, "T": 1}

// ValidateLimits checks a limits block; the helper runs the same check.
func ValidateLimits(l *Limits) error {
	if l == nil {
		return nil
	}
	if l.Memory != "" {
		m := memoryRe.FindStringSubmatch(l.Memory)
		if m == nil {
			return fmt.Errorf("limits.memory %q: a size such as 512M or 2G", l.Memory)
		}
		if n, err := strconv.Atoi(m[1]); err == nil && n < minMemory[m[2]] {
			return fmt.Errorf("limits.memory %q: at least 16M", l.Memory)
		}
	}
	if l.Tasks != 0 && (l.Tasks < 16 || l.Tasks > 65536) {
		return fmt.Errorf("limits.tasks %d: between 16 and 65536", l.Tasks)
	}
	return nil
}

// Secret types of a native stack. env sets an environment variable named by
// target; credential leaves the value as the file $CREDENTIALS_DIRECTORY/<target>.
const (
	NativeSecretEnv        = "env"
	NativeSecretCredential = "credential"
)

var (
	hexSHA256Re     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	envNameRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	credentialRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	interfaceNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
)

// hasControl reports whether s holds a control character: a newline in a
// unit file value would start a new directive.
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// validateNativeStack checks a runtime: native stack. Every value ends up in
// a systemd unit the helper writes as root, so each is checked for its exact
// form here, and again by the helper.
func validateNativeStack(name string, stack Stack) error {
	if stack.Repo != "" || stack.Path != "" {
		return fmt.Errorf("stack %q: a native stack's source is native.url; remove repo and path", name)
	}
	n := stack.Native
	if n == nil {
		return fmt.Errorf("stack %q: runtime native needs a native: block with url and sha256", name)
	}
	if !strings.HasPrefix(n.URL, "https://") || hasControl(n.URL) {
		return fmt.Errorf("stack %q: native.url must be an https URL", name)
	}
	if !hexSHA256Re.MatchString(n.SHA256) {
		return fmt.Errorf("stack %q: native.sha256 must be the file's SHA-256 as 64 lowercase hex digits", name)
	}
	if n.Binary != "" && (!filepath.IsLocal(n.Binary) || hasControl(n.Binary)) {
		return fmt.Errorf("stack %q: native.binary %q must be a relative path inside the archive", name, n.Binary)
	}
	for i, a := range n.Args {
		if hasControl(a) {
			return fmt.Errorf("stack %q: native.args[%d] holds a control character", name, i)
		}
	}
	for k, v := range n.Env {
		if !envNameRe.MatchString(k) || hasControl(v) {
			return fmt.Errorf("stack %q: native.env %q: names are letters, digits and _, values one line", name, k)
		}
	}
	for _, a := range n.Allow {
		if !IsAddrOrRange(a) {
			return fmt.Errorf("stack %q: native.allow %q is not an IP address or CIDR range", name, a)
		}
	}
	for _, i := range n.Interfaces {
		if !interfaceNameRe.MatchString(i) {
			return fmt.Errorf("stack %q: native.interfaces %q is not an interface name", name, i)
		}
	}
	if stack.Domain != "" && !strings.HasPrefix(stack.Upstream, "host:") {
		return fmt.Errorf("stack %q: a native stack with domain needs upstream host:<port>, the port it listens on", name)
	}
	if stack.Domain == "" && stack.Upstream != "" {
		return fmt.Errorf("stack %q: upstream needs domain", name)
	}
	for _, k := range []struct {
		key string
		set bool
	}{
		{"service", stack.Service != ""}, {"port", stack.Port != ""}, {"compose", stack.Compose != ""},
		{"override", stack.Override != ""}, {"env_file", stack.EnvFile != ""}, {"config", stack.ConfigFile != ""},
		{"update", stack.UpdateScript != ""}, {"branch", stack.Branch != ""},
		{"tag", stack.Tag != ""}, {"tag_pattern", stack.TagPattern != ""},
	} {
		if k.set {
			return fmt.Errorf("stack %q: %s is not valid for runtime native", name, k.key)
		}
	}
	var targets []string
	for i, sec := range stack.Secrets {
		if !strings.HasPrefix(sec.Key, name+"/") {
			return fmt.Errorf("stack %q: secrets[%d]: key %q must start with %s/; a native stack gets only its own secrets", name, i, sec.Key, name)
		}
		switch sec.Type {
		case NativeSecretEnv:
			if !envNameRe.MatchString(sec.Target) {
				return fmt.Errorf("stack %q: secrets[%d]: target %q is not an environment variable name", name, i, sec.Target)
			}
		case NativeSecretCredential:
			if !credentialRe.MatchString(sec.Target) {
				return fmt.Errorf("stack %q: secrets[%d]: target %q is not a credential name", name, i, sec.Target)
			}
		default:
			return fmt.Errorf("stack %q: secrets[%d]: type must be %q or %q for runtime native, got %q", name, i, NativeSecretEnv, NativeSecretCredential, sec.Type)
		}
		if slices.Contains(targets, sec.Target) {
			return fmt.Errorf("stack %q: secrets[%d]: target %q used twice", name, i, sec.Target)
		}
		targets = append(targets, sec.Target)
		if err := validateSecretRefGenerate("stack", name, i, sec); err != nil {
			return err
		}
	}
	return nil
}

// IsAddrOrRange reports whether s is a plain IP address or CIDR range. An address
// with a zone (fe80::1%eth0) is not one: netip takes any text as the zone, line
// breaks included, and the helper writes these values into root's unit files and
// firewall rules.
func IsAddrOrRange(s string) bool {
	if _, err := netip.ParsePrefix(s); err == nil {
		return true
	}
	a, err := netip.ParseAddr(s)
	return err == nil && a.Zone() == ""
}
