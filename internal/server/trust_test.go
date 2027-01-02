package server

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

// A hanging child would otherwise hold the worker lock past the time of its stack.
func TestRead_ReturnsWhileAChildKeepsTheOutputOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		script string
		want   error
	}{
		"command ended":    {"echo half; sleep 20 &", exec.ErrWaitDelay},
		"time is over":     {"echo half; sleep 20; true", context.DeadlineExceeded},
		"ignores the stop": {"trap '' TERM; echo half; sleep 20; sleep 20", context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			started := time.Now()
			_, err := read(command(ctx, "/bin/sh", "-c", tc.script), 1<<10)
			if took := time.Since(started); err == nil || took > 10*time.Second {
				t.Fatalf("%v after %s, want an error long before the child ends", err, took)
			}
			if tc.want == exec.ErrWaitDelay && !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRead_Limit(t *testing.T) {
	for script, want := range map[string]error{
		"printf 12345678":            nil,
		"printf 123456789":           errTooLong,
		"printf 123456789; printf 1": errTooLong,
		"yes":                        errTooLong, // never ends on its own
		"printf 1234; sleep 0.1; printf 56789; sleep 0.1; printf 1": errTooLong,
	} {
		out, err := read(command(t.Context(), "/bin/sh", "-c", script), 8)
		if !errors.Is(err, want) || want == nil && out != "12345678" || want != nil && out != "" {
			t.Errorf("%s: %q, %v, want %v", script, out, err, want)
		}
	}
}
