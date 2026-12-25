// Package impact finds repositories that may be affected by a change and checks
// the evidence an agent gives for each one.
package impact

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jiaxinnns/otto/internal/gitops"
)

const (
	maxCandidates  = 8 // repositories investigated per change
	maxSearchTerms = 5 // GitHub allows few code searches per minute
	minTermLength  = 4 // shorter names match almost everything
)

// What a downstream repository needs.
const (
	None = "none"
	Test = "test"
	Edit = "edit"
)

// Evidence points at the code that shows a dependency.
type Evidence struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Why  string `json:"why"`
}

// Link is a downstream repository found by impact analysis.
type Link struct {
	Repo       string     `json:"repo"`
	Action     string     `json:"action"`
	Confidence string     `json:"confidence"` // confirmed, likely or possible
	Goal       string     `json:"goal"`       // what to change or test
	Evidence   []Evidence `json:"evidence"`
}

// Candidate is a repository whose code mentions a changed name.
type Candidate struct {
	Repo    *gitops.Repo
	Matches []gitops.Match
}

// Finder looks for candidates near the root repository and on GitHub.
type Finder struct {
	Owner    string // only this owner's repositories are searched
	Parent   string // folder that holds the root repository
	CloneDir func(repo string) string
	Remote   bool // search GitHub too

	local map[string]*gitops.Repo
}

// Locals returns clones next to the root repository, by name.
func (f *Finder) Locals(ctx context.Context) map[string]*gitops.Repo {
	if f.local != nil {
		return f.local
	}
	f.local = map[string]*gitops.Repo{}
	entries, _ := os.ReadDir(f.Parent)
	for _, e := range entries {
		dir := filepath.Join(f.Parent, e.Name())
		if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
			continue
		}
		r, err := gitops.Open(ctx, dir)
		if err != nil || !strings.EqualFold(r.Owner(), f.Owner) || f.local[r.Name] != nil {
			continue
		}
		f.local[r.Name] = r
	}
	return f.local
}

// Get returns a prepared repository, cloning it if there is no local copy.
func (f *Finder) Get(ctx context.Context, name string) (*gitops.Repo, error) {
	r := f.Locals(ctx)[name]
	if r == nil {
		dir := f.CloneDir(name)
		if _, err := os.Stat(dir); err != nil {
			if err := gitops.Clone(ctx, name, dir); err != nil {
				return nil, err
			}
		}
		var err error
		if r, err = gitops.Open(ctx, dir); err != nil {
			return nil, err
		}
		f.local[name] = r
	}
	return r, r.Prepare(ctx)
}

// Find searches for the given names. Warnings describe anything not searched.
func (f *Finder) Find(ctx context.Context, self string, terms []string) (found []Candidate, sources, warnings []string) {
	terms = usable(terms)
	if len(terms) == 0 {
		return nil, nil, []string{"No searchable names in the change, so other repositories were not searched."}
	}
	names := map[string]bool{}
	locals := f.Locals(ctx)
	for name := range locals {
		names[name] = true
	}
	sources = append(sources, fmt.Sprintf("%d local clones next to the repository", max(0, len(locals)-1)))
	if f.Remote {
		searched := false
		for _, t := range terms[:min(len(terms), maxSearchTerms)] {
			repos, err := gitops.SearchCode(ctx, f.Owner, t)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("GitHub search for %q failed: %v", t, err))
				continue
			}
			searched = true
			for _, r := range repos {
				names[r] = true
			}
		}
		if searched {
			sources = append(sources, "GitHub code search in "+f.Owner)
		}
	}
	delete(names, self)

	ordered := make([]string, 0, len(names))
	for n := range names {
		ordered = append(ordered, n)
	}
	sort.Strings(ordered)
	for _, n := range ordered {
		if ctx.Err() != nil {
			return found, sources, warnings
		}
		r, err := f.Get(ctx, n)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s could not be opened, so its compatibility is unknown: %v", n, err))
			continue
		}
		if m := gitops.Grep(ctx, r.Dir, r.BaseSHA, terms); len(m) > 0 {
			found = append(found, Candidate{Repo: r, Matches: m})
		}
	}
	if len(found) > maxCandidates {
		sort.SliceStable(found, func(i, j int) bool { return len(found[i].Matches) > len(found[j].Matches) })
		for _, c := range found[maxCandidates:] {
			warnings = append(warnings, c.Repo.Name+" mentions the changed names but was not investigated (limit reached).")
		}
		found = found[:maxCandidates]
	}
	return found, sources, warnings
}

func usable(terms []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range terms {
		t = strings.TrimSpace(t)
		if len(t) >= minTermLength && !strings.ContainsAny(t, "\n\"") && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// CheckLink verifies that a link names a known candidate and that every piece of
// evidence exists in dir. Links that fail must not trigger any work.
func CheckLink(l Link, dir string) error {
	if len(l.Evidence) == 0 {
		return fmt.Errorf("%s: no evidence given", l.Repo)
	}
	for _, e := range l.Evidence {
		if !filepath.IsLocal(filepath.FromSlash(e.File)) {
			return fmt.Errorf("%s: evidence path %q is outside the repository", l.Repo, e.File)
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(e.File)))
		if err != nil {
			return fmt.Errorf("%s: evidence file %s does not exist", l.Repo, e.File)
		}
		if lines := strings.Count(string(b), "\n") + 1; e.Line < 1 || e.Line > lines {
			return fmt.Errorf("%s: %s has no line %d", l.Repo, e.File, e.Line)
		}
	}
	return nil
}
