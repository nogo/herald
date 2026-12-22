package deployer

import (
	"context"
	"errors"
)

// Trigger is what started a deploy.
type Trigger string

const (
	TriggerServerPush  Trigger = "server push"
	TriggerAppPush     Trigger = "app push"
	TriggerDaemonStart Trigger = "daemon start"
	// TriggerCommand is a person on the server. It is the only trigger that may
	// deploy a stack for the first time, and it approves the stack.
	TriggerCommand Trigger = "command"
)

// Outcome says how a deploy ended. docs/deploy.md defines each word.
type Outcome string

const (
	Deployed    Outcome = "deployed"
	NeedsDeploy Outcome = "needs deploy" // nothing is wrong, but a person has to start it
	Blocked     Outcome = "blocked"      // a check failed; the running app is untouched
	Failed      Outcome = "failed"       // the deploy itself failed; the app may be down
	Deploying   Outcome = "deploying"    // no result yet
)

// Bad reports whether somebody has to fix something.
func (o Outcome) Bad() bool { return o == Blocked || o == Failed }

// Request asks for one deploy.
type Request struct {
	Stack   string
	Trigger Trigger
	// Ref is the branch or tag an app push brought. Empty means the version the
	// stack should have according to its entry and its record.
	Ref string
	// Commit is the full hash of the pushed commit that waits for the answer. It
	// goes into the record, so a daemon that was interrupted can still answer.
	Commit string
}

// Result is how one deploy ended.
type Result struct {
	Stack   string  `json:"stack"`
	Outcome Outcome `json:"outcome"`
	Step    string  `json:"step,omitempty"`    // where a blocked or failed deploy stopped
	State   string  `json:"state,omitempty"`   // what the runtime says after the deploy
	Version string  `json:"version,omitempty"` // what is deployed now, or was meant to be
	Message string  `json:"message,omitempty"`
	// Err is the cause behind Message, for errors.Is. Nil unless Outcome is Bad.
	Err error `json:"-"`
}

func blocked(stack, step string, err error) Result {
	return Result{Stack: stack, Outcome: Blocked, Step: step, Message: err.Error(), Err: err}
}

// notStarted is the result of a deploy the daemon took and never began.
func notStarted(stack string, err error) Result {
	return blocked(stack, "", errors.Join(errors.New("the deploy did not start"), err))
}

// wait returns the deploy's result, or Deploying if ctx ends first.
func (a *asyncDeploy) wait(ctx context.Context) Result {
	select {
	case <-a.done:
		return a.result
	case <-ctx.Done():
		return Result{Stack: a.req.Stack, Outcome: Deploying}
	}
}
