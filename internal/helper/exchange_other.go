//go:build !linux

package helper

import "errors"

// exchange exists on Linux only, like the helper itself. The binary still builds
// elsewhere for the command line.
func exchange(_, _ string) error { return errors.ErrUnsupported }
