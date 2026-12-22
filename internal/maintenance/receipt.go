package maintenance

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nogo/herald/internal/deployer"
)

// Outcomes of a push, named like GitHub's commit status states.
const (
	OutcomeSuccess = "success"
	OutcomeFailure = "failure"
	OutcomePending = "pending" // the sync ended before a deploy did
)

// Receipt tells whoever pushed the server repo what became of the push: `git
// push` prints it for a bare repo, a commit status carries it on GitHub. It
// holds only the stacks the push concerns; Report holds the whole sync.
type Receipt struct {
	Commit  string `json:"commit"`  // the server repo commit now applied
	Outcome string `json:"outcome"` // one of the Outcome constants
	Message string `json:"message"`
	// Routes says what is wrong with each route that cannot be used.
	Routes []string          `json:"routes,omitempty"`
	Stacks []deployer.Result `json:"stacks,omitempty"`
}

// Receipt derives the push's receipt from the sync. Paths under repoDir are
// shown relative to it, as the pusher knows them.
func (r *Report) Receipt(repoDir string) Receipt {
	rc := Receipt{Commit: r.ServerRepo.NewHEAD}
	relative := func(s string) string {
		return strings.ReplaceAll(s, repoDir+string(filepath.Separator), "")
	}
	switch {
	case r.ServerRepo.Error != "":
		// A rewritten history is the usual cause.
		rc.Outcome, rc.Message = OutcomeFailure, "blocked, nothing deployed: the server repo was not updated, the pull failed: "+relative(r.ServerRepo.Error)
		return rc
	case r.Config.Error != "":
		rc.Outcome, rc.Message = OutcomeFailure, "blocked, nothing deployed: "+relative(r.Config.Error)
		return rc
	}

	names := map[deployer.Outcome][]string{}
	var firstFailure string
	for _, route := range r.Config.InvalidRoutes {
		rc.Routes = append(rc.Routes, relative(route)+"; its last working version stays")
		firstFailure = rc.Routes[0]
	}
	for _, s := range r.Stacks {
		if s.Result == nil {
			continue
		}
		res := *s.Result
		res.Message = relative(res.Message)
		rc.Stacks = append(rc.Stacks, res)
		names[res.Outcome] = append(names[res.Outcome], res.Stack)
		if firstFailure == "" && res.Outcome.Bad() {
			firstFailure = Line(res)
		}
	}

	switch {
	case firstFailure != "":
		rc.Outcome, rc.Message = OutcomeFailure, firstFailure
	case len(names[deployer.Deploying]) > 0:
		rc.Outcome, rc.Message = OutcomePending, "deploying "+strings.Join(names[deployer.Deploying], ", ")
	case len(names[deployer.Deployed]) > 0:
		rc.Outcome, rc.Message = OutcomeSuccess, "deployed "+strings.Join(names[deployer.Deployed], ", ")
	case len(names[deployer.NeedsDeploy]) > 0:
		rc.Outcome, rc.Message = OutcomeSuccess, "needs deploy: "+strings.Join(names[deployer.NeedsDeploy], ", ")
	default:
		rc.Outcome, rc.Message = OutcomeSuccess, "config applied, nothing to deploy"
	}
	return rc
}

// Line is one stack's result in a sentence.
func Line(res deployer.Result) string {
	out := res.Stack + ": " + string(res.Outcome)
	if res.Step != "" {
		out += " at " + res.Step
	}
	if res.State != "" {
		out += ", now " + res.State
	}
	if res.Message != "" {
		out += ": " + res.Message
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
	lines := slices.Clone(rc.Routes)
	for _, res := range rc.Stacks {
		lines = append(lines, Line(res))
	}
	if len(lines) == 0 {
		lines = []string{rc.Message}
	}
	for _, line := range lines {
		fmt.Fprintf(w, "  %s\n", strings.ReplaceAll(line, "\n", "\n    "))
	}
	fmt.Fprint(w, receiptPrefix)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // or "<key>" in a command arrives as \u003ckey\u003e
	if err := enc.Encode(rc); err != nil {
		return fmt.Errorf("encoding receipt: %w", err)
	}
	return nil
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
