package maintenance

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// Outcomes of a push, named like GitHub's commit status states.
const (
	OutcomeSuccess = "success"
	OutcomeFailure = "failure"
	OutcomePending = "pending" // the pass ended before a deploy did
)

// Receipt tells whoever pushed the server repo what became of the push: `git
// push` prints it for a bare repo, a commit status carries it on GitHub. It
// holds only the stacks the push concerns; Report holds the whole pass.
type Receipt struct {
	Commit  string         `json:"commit"`  // the server-repo commit now applied
	Outcome string         `json:"outcome"` // one of the Outcome constants
	Message string         `json:"message"`
	Stacks  []StackReceipt `json:"stacks,omitempty"`
}

// StackReceipt is one stack's part of a Receipt.
type StackReceipt struct {
	Stack string `json:"stack"`
	// Outcome: "deployed", "failed", "blocked" (a secret is missing),
	// "deploying" (no result yet) or "needs deploy" (changed or new, and
	// nothing deploys it on its own).
	Outcome string `json:"outcome"`
	Stage   string `json:"stage,omitempty"` // the step a failed deploy stopped in
	State   string `json:"state,omitempty"` // containers or services right after a deploy
	Message string `json:"message,omitempty"`
}

// stackReceipt translates a survey result, or reports false for a stack the
// push does not concern.
func stackReceipt(s StackReport) (StackReceipt, bool) {
	r := StackReceipt{Stack: s.Name}
	switch {
	case s.Action == "redeployed":
		r.Outcome, r.State = "deployed", s.State
	case s.Action == "deploy failed":
		r.Outcome, r.Stage, r.State, r.Message = "failed", s.Stage, s.State, s.Detail
	case s.Action == "deploy queued":
		r.Outcome = "deploying"
	case s.Action == "blocked" && s.Changed:
		r.Outcome = "blocked"
		r.Message = "missing secrets: " + strings.Join(s.MissingSecrets, ", ") + "; on the server, sudo herald secret set <key> for each, then sudo -iu herald herald signal"
	case s.Action == "needs deploy":
		r.Outcome = "needs deploy"
		r.Message = "auto_deploy is off; on the server, sudo -iu herald herald deploy " + s.Name
	case s.State == "not deployed":
		r.Outcome = "needs deploy"
		r.Message = "a first deploy is manual; on the server, sudo -iu herald herald deploy " + s.Name
	default:
		return r, false
	}
	return r, true
}

// Receipt derives the push's receipt from the pass. Paths under repoDir are
// shown relative to it, as the pusher knows them.
func (r *Report) Receipt(repoDir string) Receipt {
	rc := Receipt{Commit: r.IaC.NewHEAD}
	relative := func(s string) string {
		return strings.ReplaceAll(s, repoDir+string(filepath.Separator), "")
	}
	if r.Config.Error != "" {
		rc.Outcome, rc.Message = OutcomeFailure, "config rejected, nothing deployed: "+relative(r.Config.Error)
		return rc
	}

	names := map[string][]string{} // stack outcome → stacks
	var firstFailure string
	for _, s := range r.Stacks {
		sr, ok := stackReceipt(s)
		if !ok {
			continue
		}
		sr.Message = relative(sr.Message)
		rc.Stacks = append(rc.Stacks, sr)
		names[sr.Outcome] = append(names[sr.Outcome], sr.Stack)
		if firstFailure == "" && (sr.Outcome == "failed" || sr.Outcome == "blocked") {
			firstFailure = sr.line()
		}
	}

	switch {
	case r.IaC.Error != "":
		// A rewritten history is the usual cause. What the pass did deploy came
		// from the old checkout, so the push itself failed.
		rc.Outcome, rc.Message = OutcomeFailure, "server repo not updated, the pull failed: "+relative(r.IaC.Error)
	case firstFailure != "":
		rc.Outcome, rc.Message = OutcomeFailure, firstFailure
	case len(names["deploying"]) > 0:
		rc.Outcome, rc.Message = OutcomePending, "deploying "+strings.Join(names["deploying"], ", ")
	default:
		rc.Outcome, rc.Message = OutcomeSuccess, "config applied, nothing to deploy"
		if done := names["deployed"]; len(done) > 0 {
			rc.Message = "deployed " + strings.Join(done, ", ")
		}
	}
	return rc
}

// line is the stack's receipt in one sentence.
func (s StackReceipt) line() string {
	out := s.Stack + ": " + s.Outcome
	if s.Stage != "" {
		out += " at " + s.Stage
	}
	if s.State != "" {
		out += ", now " + s.State
	}
	if s.Message != "" {
		out += ": " + s.Message
	}
	return out
}

// receiptPrefix starts the one line of a rendered receipt a program should read.
const receiptPrefix = "herald-receipt: "

// Render writes the receipt twice: as text for a person, and as one line of
// JSON after "herald-receipt: " for a script or an agent. A push has one
// output, so both share it.
func (rc Receipt) Render(w io.Writer) error {
	fmt.Fprintf(w, "herald: %s %.7s\n", rc.Outcome, rc.Commit)
	if len(rc.Stacks) == 0 {
		fmt.Fprintf(w, "  %s\n", strings.ReplaceAll(rc.Message, "\n", "\n    "))
	}
	for _, s := range rc.Stacks {
		fmt.Fprintf(w, "  %s\n", strings.ReplaceAll(s.line(), "\n", "\n    "))
	}
	data, err := json.Marshal(rc)
	if err != nil {
		return fmt.Errorf("encoding receipt: %w", err)
	}
	_, err = fmt.Fprintf(w, "%s%s\n", receiptPrefix, data)
	return err
}

// statusLimit is GitHub's maximum commit status description length.
const statusLimit = 140

// StatusDescription is the receipt's message as GitHub shows it next to a
// commit: one line of at most 140 characters.
func (rc Receipt) StatusDescription() string {
	line := strings.Join(strings.Fields(rc.Message), " ")
	if runes := []rune(line); len(runes) > statusLimit {
		line = string(runes[:statusLimit-1]) + "…"
	}
	return line
}
