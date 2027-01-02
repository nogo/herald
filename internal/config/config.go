// Package config contains the stack types shared with the privileged helper.
package config

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Secrets maps the name of each secret of a stack to who creates its value:
// Manual, or an encoding of the random value that Herald creates. The name is
// also the variable that the app reads, and the store keeps it as STACK/NAME.
type Secrets map[string]string

// Manual marks a secret that only the operator can set.
const Manual = "manual"

var variableRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// Validate checks names and kinds. The helper calls it too, because it does not
// trust the worker, and both end up in units and command lines.
func (s Secrets) Validate() error {
	for _, name := range slices.Sorted(maps.Keys(s)) {
		if !variableRe.MatchString(name) {
			return fmt.Errorf("secret %q: use the name of a variable, with letters, digits and _", name)
		}
		switch s[name] {
		case Manual, "hex", "base64", "alphanumeric":
		default:
			return fmt.Errorf("secret %s: use manual, hex, base64 or alphanumeric, not %q", name, s[name])
		}
	}
	return nil
}

var stackNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

var secretNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// ValidSecretKey reports whether key is STACK/NAME. The store uses it as a
// path, so it holds exactly one slash and no part starts with a dot.
func ValidSecretKey(key string) bool {
	stack, name, ok := strings.Cut(key, "/")
	return ok && ValidStackName(stack) && secretNameRe.MatchString(name)
}

// ValidStackName reports whether name is safe as a directory, a Compose
// project and a part of unit and user names. A stack NAME owns the names
// herald-NAME, so it may not take one that Herald uses itself.
func ValidStackName(name string) bool {
	switch name {
	case "herald", "helper", "caddy", "events": // herald-events is the group of the event inbox
		return false
	}
	return stackNameRe.MatchString(name) && !strings.HasPrefix(name, "herald-")
}

// HeraldState reports whether /var/lib/herald-NAME is a directory of Herald
// itself. A native stack keeps its data there, and systemd would move Herald's
// directory and give it to the app. Other runtimes have no directory of that
// name. A new directory of Herald takes a dot instead, which no stack name has.
func HeraldState(name string) bool {
	switch name {
	case "server", "review", "requests", "decisions", "routes":
		return true
	}
	return false
}
