package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
)

func TestHeraldProcess(t *testing.T) {
	if os.Getenv("HERALD_TEST_PROCESS") != "1" {
		return
	}

	for i, arg := range os.Args {
		if arg == "--" {
			if err := Execute(t.Context(), os.Args[i+1:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	os.Exit(2)
}

func heraldProcess(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestHeraldProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "HERALD_TEST_PROCESS=1")
	return cmd
}
