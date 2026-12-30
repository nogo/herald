// Package config contains the stack types shared with the privileged helper.
package config

import (
	"fmt"
	"regexp"
	"strings"
)

type SecretRef struct {
	Key      string `json:"key"`
	Type     string `json:"type"`
	Target   string `json:"target"`
	Generate string `json:"generate,omitzero"`
	Length   int    `json:"length,omitzero"`
}

func (sec SecretRef) ValidateGeneration(kind, name string, i int) error {
	if sec.Generate != "" {
		switch sec.Generate {
		case "base64", "alphanumeric", "hex":
		default:
			return fmt.Errorf("%s %q: secrets[%d]: generate must be \"base64\", \"alphanumeric\", or \"hex\", got %q", kind, name, i, sec.Generate)
		}
	}
	if sec.Length != 0 {
		if sec.Generate == "" {
			return fmt.Errorf("%s %q: secrets[%d]: length requires generate to be set", kind, name, i)
		}
		if sec.Length < 16 || sec.Length > 512 {
			return fmt.Errorf("%s %q: secrets[%d]: length must be between 16 and 512, got %d", kind, name, i, sec.Length)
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
