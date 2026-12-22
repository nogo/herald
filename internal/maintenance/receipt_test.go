package maintenance

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestReceipt(t *testing.T) {
	applied := ConfigResult{Loaded: true}
	cases := []struct {
		name        string
		rep         Report
		wantOutcome string
		wantMessage string
		wantStacks  []string // "stack outcome"
	}{
		{"rejected config names paths relative to the repo",
			Report{Config: ConfigResult{Error: "stack \"shop\": compose file /data/repo/shop/compose.yml has several services"},
				Stacks: []StackReport{{Name: "wiki", Action: "needs deploy", Changed: true}}},
			OutcomeFailure, `config rejected, nothing deployed: stack "shop": compose file shop/compose.yml has several services`, nil},
		{"failed pull",
			Report{Config: applied, IaC: IaCResult{Error: "fatal: Not possible to fast-forward, aborting."}},
			OutcomeFailure, "server repo not updated, the pull failed: fatal: Not possible to fast-forward, aborting.", nil},
		{"one failure among successes fails the push",
			Report{Config: applied, Stacks: []StackReport{
				{Name: "wiki", Action: "redeployed", State: "running", Changed: true},
				{Name: "shop", Action: "deploy failed", Stage: "Compose up", State: "stopped", Detail: "image not found", Changed: true}}},
			OutcomeFailure, "shop: failed at Compose up, now stopped: image not found", []string{"wiki deployed", "shop failed"}},
		{"changed stack without its secret",
			Report{Config: applied, Stacks: []StackReport{{Name: "shop", Action: "blocked", Changed: true, MissingSecrets: []string{"shop/key"}}}},
			OutcomeFailure, "shop: blocked: missing secrets: shop/key; on the server, sudo herald secret set <key> for each, then sudo -iu herald herald signal", []string{"shop blocked"}},
		{"unchanged stack without its secret is not this push's problem",
			Report{Config: applied, Stacks: []StackReport{{Name: "shop", Action: "blocked", MissingSecrets: []string{"shop/key"}}}},
			OutcomeSuccess, "config applied, nothing to deploy", nil},
		{"result not known yet",
			Report{Config: applied, Stacks: []StackReport{{Name: "shop", Action: "deploy queued", Changed: true}, {Name: "wiki", Action: "redeployed"}}},
			OutcomePending, "deploying shop", []string{"shop deploying", "wiki deployed"}},
		{"deployed",
			Report{Config: applied, Stacks: []StackReport{{Name: "shop", Action: "redeployed"}, {Name: "wiki", Action: "redeployed"}, {Name: "old", Action: "none", State: "running"}}},
			OutcomeSuccess, "deployed shop, wiki", []string{"shop deployed", "wiki deployed"}},
		{"stacks that wait for a person are listed, not failed",
			Report{Config: applied, Stacks: []StackReport{{Name: "new", State: "not deployed", Action: "none"}, {Name: "trip", Action: "needs deploy", Changed: true}}},
			OutcomeSuccess, "config applied, nothing to deploy", []string{"new needs deploy", "trip needs deploy"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := tc.rep.Receipt("/data/repo")
			if rc.Outcome != tc.wantOutcome || rc.Message != tc.wantMessage {
				t.Errorf("receipt = %q, %q; want %q, %q", rc.Outcome, rc.Message, tc.wantOutcome, tc.wantMessage)
			}
			var got []string
			for _, s := range rc.Stacks {
				got = append(got, s.Stack+" "+s.Outcome)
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
		Stacks: []StackReceipt{{Stack: "shop", Outcome: "failed", Stage: "Compose up", Message: "exit status 1\nno such image"}}}
	var out strings.Builder
	if err := rc.Render(&out); err != nil {
		t.Fatal(err)
	}

	text, line, found := strings.Cut(out.String(), "herald-receipt: ")
	if want := "herald: failure 0123456\n  shop: failed at Compose up: exit status 1\n    no such image\n"; text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
	if !found || strings.Count(line, "\n") != 1 {
		t.Fatalf("receipt line = %q, want exactly one line", line)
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
