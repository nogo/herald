package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"strings"
	"syscall"
	"time"
)

// These accounts own Herald's files. The installer creates them.
const (
	worker   = "herald"
	reviewer = "hreview"
)

// verb is one Herald command. The same list prints the help, refuses a wrong
// call and says which account has to run the command.
type verb struct {
	name, args string
	does       string
	more       string // what --help adds
	account    string // root continues as this account
}

var verbs = [][]verb{
	{
		{"status", "", "Show what needs you, like herald alone", "Lists open requests, failures and the last result of every stack. It does not ask\nthe runtime whether an app still runs. The exit code is 1 when something failed.", worker},
		{"deploy", "STACK", "Release the current commit, or resume a stopped stack", "Asks for approval first when the stack requires it. Waits for the result.", worker},
		{"down", "STACK", "Stop a stack and hold it", "The stack stays down across pushes until you deploy it again. Run this before\nyou delete a stack from the repository.", worker},
		{"sync", "", "Apply approved infrastructure and retry failed stacks", "Skips unchanged stacks and renews an expired request.", worker},
	},
	{
		{"approve", "SHA", "Approve an infrastructure push in this terminal", "Shows the complete diff, asks once and waits for the result. Takes 7 to 40 digits\nof the commit. Only on a server that was installed with --local-approval.", reviewer},
		{"review", "[ID]", "Approve or reject any request in this terminal", "Takes the ID from herald status. Without an ID it opens the only request.\nOnly on a server that was installed with --local-approval.", reviewer},
		{"secret", "", "Manage encrypted secrets", "", ""},
	},
	{
		{"install", "", "Set up a fresh Linux server", "", ""},
		{"upgrade", "", "Update this Herald 6 server", "", ""},
		{"enroll", "", "Print a one-time code for a new passkey", "The code works for ten minutes, and only while no passkey exists.", reviewer},
		{"helper", "", "Protect a stack against changes with pin and unpin", "", ""},
		{"version", "", "Show build information", "", ""},
	},
}

// internal commands belong to the installer, Git hooks, systemd and Herald
// itself. The help leaves them out.
var internal = []verb{
	{name: "init"}, {name: "check-push"}, {name: "receive"}, {name: "drain"}, {name: "follow"}, {name: "approvals"}, {name: "webhook"},
}

func find(name string) (verb, bool) {
	for _, group := range append(verbs, internal) {
		for _, v := range group {
			if v.name == name {
				return v, true
			}
		}
	}
	return verb{}, false
}

func (v verb) usage() string { return strings.TrimSpace("sudo herald " + v.name + " " + v.args) }

// takes reports whether the command accepts n arguments. [ID] is optional.
func (v verb) takes(n int) bool {
	if v.args == "" {
		return n == 0
	}
	return n == 1 || n == 0 && strings.HasPrefix(v.args, "[")
}

func (s server) help() {
	s.announce(true, "Your agent proposes.", "You approve.", "Your server deploys.")
	fmt.Fprintf(s.out, "  %-14s Show what needs you\n", "sudo herald")
	for _, group := range verbs {
		fmt.Fprintln(s.out)
		for _, v := range group {
			fmt.Fprintf(s.out, "  %-14s %s\n", strings.TrimSpace(v.name+" "+v.args), v.does)
		}
	}
	fmt.Fprintln(s.out, "\n  herald COMMAND --help explains one command.")
}

func (s server) explain(v verb) {
	fmt.Fprintf(s.out, "%s\n\n  %s\n", v.does, v.usage())
	if v.more != "" {
		fmt.Fprintf(s.out, "\n%s\n", v.more)
	}
}

// Shown marks a failure that the output already explains, so that the caller
// only sets the exit code.
type Shown struct{ Err error }

func (e Shown) Error() string { return e.Err.Error() }
func (e Shown) Unwrap() error { return e.Err }

// as runs Herald again under another account. Of root's environment, only the
// wish for plain text goes along.
func as(ctx context.Context, account string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, "runuser", append([]string{"-u", account, "--", "/usr/local/bin/herald"}, args...)...)
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/home/" + account}
	if os.Getenv("NO_COLOR") != "" {
		c.Env = append(c.Env, "NO_COLOR=1")
	}
	return c
}

// explained drops the bare "exit status 1" of a Herald process that has
// already printed its own error.
func explained(err error) error {
	if exit := new(exec.ExitError); errors.As(err, &exit) {
		return Shown{Err: err}
	}
	return err
}

// handOver continues a root command as the account that owns the files. That
// account never gets root's terminal. A compromised worker could otherwise read
// what root types, or type into root's shell.
func (s server) handOver(ctx context.Context, account string, args ...string) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	c := as(ctx, account, args...)
	if s.terminal {
		c.Env = append(c.Env, "CLICOLOR_FORCE=1")
	}
	// A bare *os.File would pass the terminal itself. This forces a pipe.
	c.Stdout, c.Stderr = struct{ io.Writer }{s.out}, struct{ io.Writer }{os.Stderr}
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Ctrl-C does not reach the new session. Pass it on to everything in there,
	// builds too.
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGINT) }
	c.WaitDelay = 10 * time.Second
	err := c.Run()
	if ctx.Err() != nil {
		return errors.New("interrupted, sudo herald shows what is unfinished")
	}
	return explained(err)
}

// needsRoot reports that an ordinary user called a command that belongs to
// another account. That account itself may run it directly.
func needsRoot(account string) bool {
	u, err := user.Current()
	return err != nil || u.Username != account
}

func rootHint(args []string) error {
	return errors.New("run this as root: sudo herald " + strings.Join(args, " "))
}
