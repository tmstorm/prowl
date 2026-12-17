package core

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tmstorm/prowl/internal/gh"
)

// Agree is true when two findings point at the same problem: the same file
// within a few lines, or both about the PR itself.
func Agree(a, b Finding) bool {
	if a.Path != b.Path {
		return false
	}
	if a.Path == "" {
		return a.Title == b.Title
	}
	d := a.Line - b.Line
	return d >= -3 && d <= 3
}

var severityRank = map[Severity]int{MustFix: 0, ShouldFix: 1, Nit: 2}

// Combine merges the findings of several agents' reviews into one list, as
// they are posted: excluded findings left out (unless all), and a finding
// two agents agree on kept once, at the higher severity. With all, a finding
// one agent left out and another didn't is the live one, so it is excluded
// only when every agent left it out. Findings from the
// same agent are never merged, however close.
func Combine(runs []*Review, all bool) []Finding {
	return combine(runs, all, nil)
}

// combine is Combine, calling merged with each finding it keeps and the
// index in the combined list it went into.
func combine(runs []*Review, all bool, merged func(r *Review, finding, into int)) []Finding {
	var out []Finding
	for _, r := range runs {
		if !r.Finished() {
			continue
		}
		earlier := len(out)
	next:
		for j, f := range r.Findings {
			if f.Excluded && !all {
				continue
			}
			for i := range out[:earlier] {
				if Agree(out[i], f) {
					switch {
					case out[i].Excluded && !f.Excluded:
						out[i] = f
					case out[i].Excluded == f.Excluded && severityRank[f.Severity] < severityRank[out[i].Severity]:
						out[i].Severity = f.Severity
					}
					if merged != nil {
						merged(r, j, i)
					}
					continue next
				}
			}
			if merged != nil {
				merged(r, j, len(out))
			}
			out = append(out, f)
		}
	}
	return out
}

// FindingsMarkdown renders the current reviews' findings, combined, for
// another agent (or a person) to act on, then each reviewer's notes from
// notes (by reviewer, as Notes returns them): what it held back or
// couldn't check. Excluded findings are left out unless all is set, but keep
// their numbers, so prowl dismiss means the same finding after each one. A
// finding or note from a review of an older commit than the newest review
// says so, since a reviewer's latest review can trail the branch by weeks.
// The newest review is the last one made: a slow review of an older commit
// can finish last, and revising one starts it again on the same commit.
func FindingsMarkdown(runs []*Review, notes map[string][]Note, key, currentHead string, all bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Review findings for %s\n\n", key)
	var at *Review
	for _, r := range runs {
		if r.Finished() {
			if at == nil || r.ID > at.ID {
				at = r
			}
		}
	}
	if at != nil {
		fmt.Fprintf(&b, "Reviewed at commit %s.", reviewedAt(at))
		if currentHead != "" && at.HeadOid != "" && currentHead != at.HeadOid {
			b.WriteString(" The branch has moved since, so some findings may already be fixed.")
		}
		b.WriteString("\n\n")
	}
	n, shown := 0, 0
	for _, f := range Combine(runs, true) {
		n++
		if f.Excluded && !all {
			continue
		}
		shown++
		loc := "the PR description"
		if f.Path != "" {
			loc = fmt.Sprintf("`%s:%d`", f.Path, f.Line)
		}
		fmt.Fprintf(&b, "## %d. %s: %s\n\n%s\n\n", n, f.Severity, f.Title, loc)
		if r := olderReview(runs, f, at); r != nil {
			fmt.Fprintf(&b, "%s raised this at commit %s, before the newest review, so check it still applies.\n\n", ReviewerTitle(r.Reviewer()), reviewedAt(r))
		}
		b.WriteString(strings.TrimSpace(f.Body) + "\n")
		if f.Rule != "" {
			fmt.Fprintf(&b, "\nRule: %s\n", f.Rule)
		}
		if f.Excluded {
			b.WriteString("\n(excluded by the reviewer)\n")
		}
		b.WriteString("\n")
	}
	if shown == 0 {
		b.WriteString("No findings.\n")
	}
	for _, r := range runs {
		var said []string
		for _, e := range notes[r.Reviewer()] {
			if e.Who == "agent" {
				said = append(said, strings.TrimSpace(e.Text))
			}
		}
		if len(said) == 0 {
			continue
		}
		from := ReviewerTitle(r.Reviewer())
		if older(r, at) {
			from += ", at commit " + reviewedAt(r)
		}
		fmt.Fprintf(&b, "\n## Note from %s\n\n%s\n", from, strings.Join(said, "\n\n"))
	}
	return b.String()
}

// reviewedAt names the commit r reviewed, and when: "3d6b05e on 2026-12-02 05:08".
func reviewedAt(r *Review) string {
	if r.FinishedAt.IsZero() {
		return gh.Short(r.HeadOid)
	}
	return gh.Short(r.HeadOid) + " on " + r.FinishedAt.Format("2006-01-02 15:04")
}

// older reports whether r reviewed another commit than the newest review, at.
func older(r, at *Review) bool {
	return at != nil && r.HeadOid != "" && at.HeadOid != "" && r.HeadOid != at.HeadOid
}

// olderReview is the review of an older commit that raised f, or nil when a
// review of the newest review's commit raised it too.
func olderReview(runs []*Review, f Finding, at *Review) *Review {
	var from *Review
	for _, r := range runs {
		if !r.Finished() || !slices.ContainsFunc(r.Findings, func(g Finding) bool { return Agree(f, g) }) {
			continue
		}
		if !older(r, at) {
			return nil
		}
		if from == nil {
			from = r
		}
	}
	return from
}

// HandoffPrompt asks a coding agent in the author's checkout to deal with the
// findings, without treating them as gospel.
func HandoffPrompt(findings string) string {
	return "Check these review findings against the code on this branch and fix the ones that hold up. " +
		"Verify each one first; if you disagree with a finding, say why instead of changing code, and run `prowl dismiss N --reason \"why\"` so the next review doesn't raise it again (only I can dismiss a must-fix). " +
		"A \"Note from\" section is the reviewer writing to me, not a finding: don't change code for it, but tell me anything in it I should act on. " +
		"Don't commit or push; I'll review your changes.\n\n" + findings
}
