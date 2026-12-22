package doctor

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// NeedsAction reports whether somebody has to do something. A warning does not
// count.
func (di *Diagnosis) NeedsAction() bool { return len(di.problems(SeverityAttention)) > 0 }

// Problems lists everything that is not healthy: what needs action first, and
// within that the stacks first.
func (di *Diagnosis) Problems() []Check {
	return append(di.problems(SeverityAttention), di.problems(SeverityWarning)...)
}

// RenderProblems writes a one-line verdict and every problem with its fix.
func (di *Diagnosis) RenderProblems(w io.Writer) {
	attention, warnings := di.problems(SeverityAttention), di.problems(SeverityWarning)
	fmt.Fprintln(w, verdict(len(di.Checks)-len(attention)-len(warnings), len(attention), len(warnings)))
	renderProblems(w, "Needs attention", attention)
	renderProblems(w, "Warnings", warnings)
}

// RenderDetails writes the healthy checks, how each stack is wired and what the
// last sync did. Layout only — no color.
func (di *Diagnosis) RenderDetails(w io.Writer) {
	fmt.Fprintln(w, "\nHealthy")
	di.renderGroupedOK(w)
	di.renderInventory(w)
	di.renderLastSync(w)
}

func verdict(ok, attn, warn int) string {
	if attn == 0 && warn == 0 {
		return fmt.Sprintf("✓ Healthy · %d checks passed", ok)
	}
	var parts []string
	if attn > 0 {
		parts = append(parts, fmt.Sprintf("%d need attention", attn))
	}
	if warn > 0 {
		parts = append(parts, fmt.Sprintf("%d warning(s)", warn))
	}
	glyph := "⚠"
	if attn > 0 {
		glyph = "✗"
	}
	return fmt.Sprintf("%s %s · %d ok", glyph, strings.Join(parts, " · "), ok)
}

// renderGroupedOK prints one line per category listing its passing checks, so the
// healthy majority is a compact block instead of a long flat list.
func (di *Diagnosis) renderGroupedOK(w io.Writer) {
	byCat := map[string][]string{}
	for _, c := range di.Checks {
		if c.Severity == SeverityOK {
			byCat[c.Category] = append(byCat[c.Category], c.Label)
		}
	}
	width := 0
	for _, cat := range categoryOrder {
		if len(byCat[cat]) > 0 && len(cat) > width {
			width = len(cat)
		}
	}
	for _, cat := range categoryOrder {
		labels := byCat[cat]
		if len(labels) == 0 {
			continue
		}
		// The inventory below lists the webhooks by name.
		var summary string
		switch cat {
		case catWebhooks:
			summary = fmt.Sprintf("%d/%d active", len(labels), len(di.Webhooks))
		default:
			summary = strings.Join(labels, " · ")
		}
		fmt.Fprintf(w, "  %-*s   %s\n", width, cat, summary)
	}
}

func (di *Diagnosis) problems(sev Severity) []Check {
	var out []Check
	for _, c := range di.Checks {
		if c.Severity == sev {
			out = append(out, c)
		}
	}
	slices.SortStableFunc(out, func(a, b Check) int {
		return slices.Index(categoryOrder, a.Category) - slices.Index(categoryOrder, b.Category)
	})
	return out
}

func renderProblems(w io.Writer, heading string, checks []Check) {
	if len(checks) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s\n", heading)
	for _, c := range checks {
		fmt.Fprintf(w, "  %s\n", c.Label)
		if c.Detail != "" {
			fmt.Fprintf(w, "      %s\n", strings.ReplaceAll(c.Detail, "\n", "\n      "))
		}
		if c.Fix != "" {
			fmt.Fprintf(w, "      → %s\n", c.Fix)
		}
	}
}

func (di *Diagnosis) renderInventory(w io.Writer) {
	if len(di.Stacks) == 0 && len(di.Webhooks) == 0 {
		return
	}
	fmt.Fprintf(w, "\nInventory\n")

	whState := map[string]string{}
	for _, wh := range di.Webhooks {
		whState[wh.Repo] = wh.State
	}
	shown := map[string]bool{}

	width := 0
	for _, s := range di.Stacks {
		if n := len(s.Name); n > width {
			width = n
		}
	}
	// One block per stack: a header line with its key facts, then its wiring —
	// webhook, secrets, update hook — nested underneath (names/targets, never values).
	for _, s := range di.Stacks {
		parts := []string{s.Source, s.Domain}
		if s.DeployRef != "" {
			parts = append(parts, s.DeployRef)
		}
		if strings.HasPrefix(s.Source, "path:") {
			if s.AutoDeploy {
				parts = append(parts, "auto-deploy")
			} else {
				parts = append(parts, "manual")
			}
		}
		fmt.Fprintf(w, "  %-*s   %s\n", width, s.Name, strings.Join(parts, " · "))
		if repo, _, ok := strings.Cut(s.Source, "@"); ok {
			if state, found := whState[repo]; found {
				fmt.Fprintf(w, "  %-*s   webhook: %s\n", width, "", state)
				shown[repo] = true
			}
		}
		for _, sec := range s.Secrets {
			fmt.Fprintf(w, "  %-*s   secret: %s\n", width, "", sec)
		}
		if s.Update != "" {
			fmt.Fprintf(w, "  %-*s   update: %s\n", width, "", s.Update)
		}
	}

	// Webhooks for repos not bound to a stack (e.g. the server repo).
	var other []WebhookInventory
	for _, wh := range di.Webhooks {
		if !shown[wh.Repo] {
			other = append(other, wh)
		}
	}
	if len(other) > 0 {
		owidth := 0
		for _, wh := range other {
			if len(wh.Repo) > owidth {
				owidth = len(wh.Repo)
			}
		}
		fmt.Fprintf(w, "\n  Server repo\n")
		for _, wh := range other {
			fmt.Fprintf(w, "  %-*s   webhook: %s\n", owidth, wh.Repo, wh.State)
		}
	}
}

func (di *Diagnosis) renderLastSync(w io.Writer) {
	if di.LastSync == nil {
		return
	}
	r := di.LastSync
	fmt.Fprintf(w, "\nLast sync\n")
	if !r.FinishedAt.IsZero() {
		fmt.Fprintf(w, "  finished: %s\n", r.FinishedAt.Local().Format(time.RFC3339))
	}
	if r.ServerRepo.NewHEAD != "" {
		if r.ServerRepo.OldHEAD != "" && r.ServerRepo.OldHEAD != r.ServerRepo.NewHEAD {
			fmt.Fprintf(w, "  server repo: %s → %s\n", r.ServerRepo.OldHEAD, r.ServerRepo.NewHEAD)
		} else {
			fmt.Fprintf(w, "  server repo: %s\n", r.ServerRepo.NewHEAD)
		}
	}
	fmt.Fprintf(w, "  webhooks: %d synced, %d created, %d pruned\n",
		r.Webhooks.Synced, r.Webhooks.Created, r.Webhooks.Pruned)
	if len(r.Errors) > 0 {
		fmt.Fprintf(w, "  errors: %d (see last-sync.json)\n", len(r.Errors))
	}
}
