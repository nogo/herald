// Package runner provides shared command execution helpers.
package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/term"
)

// isTTY reports whether stdout is an interactive terminal.
func isTTY() bool {
	f, ok := any(os.Stdout).(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// RunCmd creates a command from name+args, optionally sets dir, and runs it via RunExecCmd.
func RunCmd(ctx context.Context, logger *slog.Logger, dir string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	return RunExecCmd(ctx, logger, cmd)
}

// RunCmdStream is like RunCmd but sends stdout and stderr to the provided writers
// instead of using TTY detection or slog buffering. When both writers are nil,
// it falls through to RunExecCmd with its default behavior.
func RunCmdStream(ctx context.Context, logger *slog.Logger, dir string, stdout, stderr io.Writer, name string, args ...string) error {
	if stdout == nil && stderr == nil {
		return RunCmd(ctx, logger, dir, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	tail := &tailWriter{w: stderr}
	cmd.Stdout = stdout
	cmd.Stderr = tail
	if stdout == stderr {
		cmd.Stdout = tail // the same writer twice, so exec never writes to it from two goroutines
	}
	start := time.Now()
	runErr := cmd.Run()
	dur := time.Since(start).Round(time.Millisecond)
	if runErr != nil {
		return withTail(fmt.Errorf("%s: %w (duration: %s)", cmd.Path, runErr, dur), string(tail.last))
	}
	return nil
}

// tailWriter passes everything on to w and remembers the end of it, for the
// error: whoever reads that later did not see the stream.
type tailWriter struct {
	w    io.Writer
	last []byte
}

const tailSize = 2048

func (t *tailWriter) Write(p []byte) (int, error) {
	t.last = append(t.last, p[max(0, len(p)-tailSize):]...)
	if over := len(t.last) - tailSize; over > 0 {
		t.last = append(t.last[:0], t.last[over:]...)
	}
	return t.w.Write(p)
}

// withTail adds the last lines of a command's output to its error. Whoever gets
// the error (a git push, a record) cannot read the log, and "exit status 1"
// alone explains nothing.
func withTail(err error, output string) error {
	if tail := lastLines(output, 5); tail != "" {
		return fmt.Errorf("%w\n%s", err, tail)
	}
	return err
}

// RunExecCmd executes a pre-built command and returns an error on non-zero exit.
//
// When stdout is a TTY (interactive deploy), output streams directly to the
// terminal so progress is visible in real time.
//
// When stdout is not a TTY (daemon / journald), output is buffered and logged
// line-by-line: stdout at INFO, stderr at WARN on success or ERROR on failure.
func RunExecCmd(ctx context.Context, logger *slog.Logger, cmd *exec.Cmd) error {
	name := cmd.Path
	start := time.Now()

	if isTTY() {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		runErr := cmd.Run()
		dur := time.Since(start).Round(time.Millisecond)
		if runErr != nil {
			return fmt.Errorf("%s: %w (duration: %s)", name, runErr, dur)
		}
		logger.Info("command completed", "cmd", name, "duration", dur)
		return nil
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	dur := time.Since(start).Round(time.Millisecond)

	logLines := func(output string, level slog.Level) {
		for line := range strings.Lines(output) {
			line = strings.TrimRight(line, "\n\r")
			if line != "" {
				logger.Log(ctx, level, line, "cmd", name)
			}
		}
	}

	logLines(stdout.String(), slog.LevelInfo)
	if stderr.Len() > 0 {
		stderrLevel := slog.LevelWarn
		if runErr != nil {
			stderrLevel = slog.LevelError
		}
		logLines(stderr.String(), stderrLevel)
	}

	if runErr != nil {
		return withTail(fmt.Errorf("%s: %w (duration: %s)", name, runErr, dur), stderr.String())
	}

	logger.Info("command completed", "cmd", name, "duration", dur)
	return nil
}

// lastLines returns the last n non-blank lines of s.
func lastLines(s string, n int) string {
	var lines []string
	for line := range strings.Lines(s) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
