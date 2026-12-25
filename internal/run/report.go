package run

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jiaxinnns/otto/internal/impact"
	"github.com/jiaxinnns/otto/internal/verify"
	"github.com/jiaxinnns/otto/internal/workflow"
)

// ReportPath is where the final report is written.
func (r *Run) ReportPath() string { return filepath.Join(r.Dir, "report.md") }

func (r *Run) writeReport(result error) error {
	var b strings.Builder
	outcome := "Finished"
	if result != nil {
		outcome = "Did not finish cleanly: " + result.Error()
	}
	fmt.Fprintf(&b, "# Otto run %s\n\n**Task:** %s\n\n**Outcome:** %s\n\n", r.ID, r.opts.Goal, outcome)
	u := r.engine.Usage
	fmt.Fprintf(&b, "**Time:** %s. **Agent calls:** %d. **Tokens:** %d in, %d out.", time.Since(r.started).Round(time.Second), u.Calls, u.Input, u.Output)
	if u.CostUSD > 0 {
		fmt.Fprintf(&b, " **Reported cost:** $%.2f.", u.CostUSD)
	}
	b.WriteString("\n\n")
	for _, n := range r.opts.Notes {
		fmt.Fprintf(&b, "- %s\n", n)
	}
	for _, t := range r.ordered() {
		fmt.Fprintf(&b, "\n## %s\n\n**State:** %s\n\n", t.Repo.Name, t.State)
		switch {
		case t.PR != "":
			fmt.Fprintf(&b, "**Draft PR:** %s\n\n", t.PR)
		case t.PRError != "":
			fmt.Fprintf(&b, "**No PR was created:** %s\n\n", t.PRError)
		case !t.HasChanges():
			b.WriteString("No changes were needed.\n\n")
		default:
			fmt.Fprintf(&b, "**Branch:** `%s` in `%s` (no PR)\n\n", t.Branch, t.Repo.Dir)
		}
		b.WriteString(details(t))
		fmt.Fprintf(&b, "\nLogs: `%s`\n", filepath.Join(t.Folder, "logs"))
	}
	if err := os.MkdirAll(r.Dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(r.ReportPath(), []byte(b.String()), 0o600)
}

func (r *Run) prBody(t *workflow.RepoTask) string {
	var b strings.Builder
	b.WriteString(details(t))
	if len(r.Tasks) > 1 {
		b.WriteString("\n## Related pull requests\n\nMerge in this order:\n\n")
		n := 0
		for _, o := range r.ordered() {
			if !o.HasChanges() && o.State == workflow.Ready {
				continue
			}
			n++
			link := o.PR
			switch {
			case o == t:
				link = "this pull request"
			case o.State != workflow.Ready:
				link = "stopped, no pull request"
			case link == "":
				link = "not created"
			}
			fmt.Fprintf(&b, "%d. %s: %s\n", n, o.Repo.Name, link)
		}
	}
	if len(t.Ups) > 0 {
		b.WriteString("\nCI here may fail until the upstream change is merged and released.\n")
	}
	b.WriteString("\n---\nCreated by Otto. Review before merging.\n")
	return b.String()
}

func details(t *workflow.RepoTask) string {
	var b strings.Builder
	if u := t.Unresolved(); len(u) > 0 {
		b.WriteString("## Unresolved failures\n\n")
		if t.Accepted == t.HeadSHA {
			b.WriteString("The developer who ran Otto chose to continue despite these:\n\n")
		}
		for _, x := range u {
			fmt.Fprintf(&b, "- %s\n", x)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "## Summary\n\n%s\n\n", t.Summary)
	fmt.Fprintf(&b, "**Risk:** %s", t.Tier)
	if t.Approved {
		b.WriteString(" (approved)")
	}
	b.WriteString("\n\n")
	for _, why := range t.RiskReasons {
		fmt.Fprintf(&b, "- %s\n", why)
	}

	b.WriteString("\n## Checks\n\n")
	if len(t.Results) == 0 {
		b.WriteString("No checks ran.\n")
	} else {
		b.WriteString("| Check | Repository | Result | Commit | Note |\n| --- | --- | --- | --- | --- |\n")
		for _, r := range sorted(t.Results) {
			fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %s |\n", cell(r.Check.Command()), r.Check.Repo, r.Status, short(r.Commit), cell(r.Note))
		}
	}
	compat := t.Compatibility()
	names := make([]string, 0, len(compat))
	for n := range compat {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(&b, "\nCompatibility with %s at %s: **%s**", n, short(t.TestedWith[n]), compat[n])
		if compat[n] == verify.Unverified {
			b.WriteString(" (no passing test was shown to use the new version)")
		}
		b.WriteString("\n")
	}

	if len(t.Links) > 0 || len(t.Searched) > 0 {
		b.WriteString("\n## Other repositories\n\n")
		if len(t.Searched) > 0 {
			fmt.Fprintf(&b, "Searched: %s. Other uses may exist.\n\n", strings.Join(t.Searched, "; "))
		}
		for _, l := range t.Links {
			fmt.Fprintf(&b, "- %s: %s, %s. %s\n", l.Repo, map[string]string{
				impact.None: "not affected", impact.Test: "tested", impact.Edit: "needs changes"}[l.Action], l.Confidence, oneLine(l.Goal))
			for _, e := range l.Evidence {
				fmt.Fprintf(&b, "  - `%s:%d` %s\n", e.File, e.Line, oneLine(e.Why))
			}
		}
	}

	var notes []string
	for _, f := range t.Findings {
		if !f.Blocking {
			notes = append(notes, "Review note: "+f.String())
		}
	}
	notes = append(notes, t.Warnings...)
	if len(notes) > 0 {
		b.WriteString("\n## Notes and warnings\n\n")
		for _, n := range notes {
			fmt.Fprintf(&b, "- %s\n", oneLine(n))
		}
	}
	return b.String()
}

func sorted(m map[string]verify.Result) []verify.Result {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]verify.Result, len(keys))
	for i, k := range keys {
		out[i] = m[k]
	}
	return out
}

func short(sha string) string { return sha[:min(8, len(sha))] }

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func cell(s string) string { return strings.ReplaceAll(oneLine(s), "|", `\|`) }
