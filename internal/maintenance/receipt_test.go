package maintenance

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/deployer"
)

func TestReceipt(t *testing.T) {
	stacks := func(results ...deployer.Result) []StackReport {
		out := []StackReport{{Name: "old", Compared: deployer.Same}}
		for _, r := range results {
			out = append(out, StackReport{Name: r.Stack, Compared: deployer.Changed, Result: &r})
		}
		return out
	}
	cases := []struct {
		name        string
		rep         Report
		wantOutcome string
		wantMessage string
		wantStacks  []string // "stack outcome"
	}{
		{"unusable config names paths relative to the repo",
			Report{Config: ConfigResult{Error: "config /data/repo/config.yml: server.name is required"}},
			OutcomeFailure, "blocked, nothing deployed: config config.yml: server.name is required", nil},
		{"failed pull",
			Report{ServerRepo: PullResult{Error: "fatal: Not possible to fast-forward, aborting."}},
			OutcomeFailure, "blocked, nothing deployed: the server repo was not updated, the pull failed: fatal: Not possible to fast-forward, aborting.", nil},
		{"one failure among successes fails the push",
			Report{Stacks: stacks(
				deployer.Result{Stack: "wiki", Outcome: deployer.Deployed, State: "running"},
				deployer.Result{Stack: "shop", Outcome: deployer.Failed, Step: "Compose up", State: "stopped", Message: "exit status 1"})},
			OutcomeFailure, "shop: failed at Compose up, now stopped: exit status 1", []string{"wiki deployed", "shop failed"}},
		{"a blocked stack fails the push",
			Report{Stacks: stacks(deployer.Result{Stack: "shop", Outcome: deployer.Blocked, Step: "Check", Message: "missing secrets: shop/key"})},
			OutcomeFailure, "shop: blocked at Check: missing secrets: shop/key", []string{"shop blocked"}},
		{"result not known yet",
			Report{Stacks: stacks(deployer.Result{Stack: "shop", Outcome: deployer.Deploying}, deployer.Result{Stack: "wiki", Outcome: deployer.Deployed})},
			OutcomePending, "deploying shop", []string{"shop deploying", "wiki deployed"}},
		{"deployed",
			Report{Stacks: stacks(deployer.Result{Stack: "shop", Outcome: deployer.Deployed}, deployer.Result{Stack: "new", Outcome: deployer.NeedsDeploy})},
			OutcomeSuccess, "deployed shop", []string{"shop deployed", "new needs deploy"}},
		{"stacks that wait for a person are named, not failed",
			Report{Stacks: stacks(deployer.Result{Stack: "new", Outcome: deployer.NeedsDeploy})},
			OutcomeSuccess, "needs deploy: new", []string{"new needs deploy"}},
		{"nothing to do", Report{Stacks: stacks()}, OutcomeSuccess, "config applied, nothing to deploy", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := tc.rep.Receipt("/data/repo")
			if rc.Outcome != tc.wantOutcome || rc.Message != tc.wantMessage {
				t.Errorf("receipt = %q, %q; want %q, %q", rc.Outcome, rc.Message, tc.wantOutcome, tc.wantMessage)
			}
			var got []string
			for _, s := range rc.Stacks {
				got = append(got, s.Stack+" "+string(s.Outcome))
			}
			if !slices.Equal(got, tc.wantStacks) {
				t.Errorf("stacks = %q, want %q", got, tc.wantStacks)
			}
		})
	}
}

// A push has one output for the person and the agent: text first, then one line
// of JSON that says the same.
func TestReceiptRender(t *testing.T) {
	rc := Receipt{Commit: "0123456789abcdef", Outcome: OutcomeFailure, Message: "m",
		Stacks: []deployer.Result{{Stack: "shop", Outcome: deployer.Failed, Step: "Compose up", Message: "exit status 1\nset <key> & go"}}}
	var out strings.Builder
	if err := rc.Render(&out); err != nil {
		t.Fatal(err)
	}

	text, line, found := strings.Cut(out.String(), "herald-receipt: ")
	if want := "herald: failure 0123456\n  shop: failed at Compose up: exit status 1\n    set <key> & go\n"; text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
	if !found || strings.Count(line, "\n") != 1 {
		t.Fatalf("receipt line = %q, want exactly one line", line)
	}
	if !strings.Contains(line, `"step":"Compose up"`) || !strings.Contains(line, "<key> & go") {
		t.Errorf("receipt line = %q, want a step and a readable command", line)
	}
	var back Receipt
	if err := json.Unmarshal([]byte(line), &back); err != nil {
		t.Fatal(err)
	}
	if back.Commit != rc.Commit || back.Stacks[0] != rc.Stacks[0] {
		t.Errorf("JSON = %+v, want %+v", back, rc)
	}
}

func TestReceiptStatusDescription(t *testing.T) {
	if got := (Receipt{Message: "a\n  b"}).StatusDescription(); got != "a b" {
		t.Errorf("description = %q, want one line", got)
	}
	desc := Receipt{Message: strings.Repeat("x", 300)}.StatusDescription()
	if n := len([]rune(desc)); n != 140 || !strings.HasSuffix(desc, "…") {
		t.Errorf("long description: %d runes, want 140 ending in …", n)
	}
}
