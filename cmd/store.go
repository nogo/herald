package cmd

import (
	"os"

	"github.com/nogo/herald/internal/deployer"
	"github.com/nogo/herald/internal/helper"
	"github.com/nogo/herald/internal/secrets"
)

// openStore returns the secret store for dir: the root helper's when its
// socket exists, else the local store the herald user holds (servers set up
// before the helper, and tests).
func openStore(dir string) *secrets.Store {
	if _, err := os.Stat(helper.DefaultSocket); err == nil {
		return secrets.NewRemoteStore(helper.DefaultSocket)
	}
	return secrets.NewStore(dir)
}

// quadletRuntime returns the helper client for Quadlet deploys, or nil when
// no helper runs; the deployer then fails Quadlet stacks with a fix.
func quadletRuntime() deployer.QuadletRuntime {
	c, err := helper.Dial(helper.DefaultSocket)
	if err != nil {
		return nil // an untyped nil: a nil *helper.Client would not compare equal
	}
	return c
}

// nativeRuntime returns the helper client for native deploys, or nil when no
// helper runs.
func nativeRuntime() deployer.NativeRuntime {
	c, err := helper.Dial(helper.DefaultSocket)
	if err != nil {
		return nil
	}
	return c
}
