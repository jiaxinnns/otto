// Package verify decides which checks may run, in what order, and what their
// results mean.
package verify

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jiaxinnns/otto/internal/manifest"
)

// Kinds of check, from cheapest to most expensive.
var Kinds = []string{"format", "lint", "typecheck", "build", "unit", "integration", "e2e"}

// Check is a verification command proposed by an agent.
type Check struct {
	Repo      string   `json:"repo"`
	Name      string   `json:"name"`
	Args      []string `json:"args"`
	Source    string   `json:"source_file"` // where the command was found
	Kind      string   `json:"kind"`
	Relevance int      `json:"relevance"` // 1 same area, 2 direct consumer, 3 changed code
	Risk      int      `json:"risk"`      // 1-3, consequence if the component breaks
	Covers    []string `json:"covers"`    // files or folders the check exercises
	Needs     string   `json:"needs"`     // missing secret or service, if any
}

// Key identifies a check within a run.
func (c Check) Key() string { return c.Repo + "\x00" + strings.Join(c.Args, "\x00") }

// Command is the check as a person would type it.
func (c Check) Command() string { return strings.Join(c.Args, " ") }

// IsTest reports whether the check runs code rather than inspecting it.
func (c Check) IsTest() bool { return slices.Contains([]string{"unit", "integration", "e2e"}, c.Kind) }

// Mandatory checks always run and ignore the time budget. Go decides this, not
// the agent.
func (c Check) Mandatory(self string) bool {
	return c.Repo == self && (!c.IsTest() || c.Kind == "unit" && c.Relevance >= 3)
}

// Estimate is the assumed duration before a check has been measured.
func (c Check) Estimate() time.Duration {
	switch c.Kind {
	case "integration":
		return 5 * time.Minute
	case "e2e":
		return 15 * time.Minute
	}
	return time.Minute
}

// Status is the outcome of a check.
type Status string

// Only Passed counts as success.
const (
	Passed      Status = "Passed"
	Failed      Status = "Failed"
	Flaky       Status = "Flaky"       // failed, then passed unchanged
	PreExisting Status = "PreExisting" // also fails on the original commit
	Skipped     Status = "Skipped"
	Unverified  Status = "Unverified" // could not prove the candidate was used
)

// Result records one check at one commit.
type Result struct {
	Check    Check
	Status   Status
	Commit   string
	With     map[string]string // upstream repository to candidate commit
	Duration time.Duration
	Note     string
	Output   string // tail, for repairs and reports
	Log      string
}

// Rank orders checks by relevance x risk per estimated minute.
func Rank(checks []Check, measured map[string]time.Duration) []Check {
	out := slices.Clone(checks)
	score := func(c Check) float64 {
		minutes := max(Expected(c, measured).Minutes(), 0.1)
		return float64(clamp(c.Relevance)*clamp(c.Risk)) / minutes
	}
	sort.SliceStable(out, func(i, j int) bool { return score(out[i]) > score(out[j]) })
	return out
}

// Expected is the measured duration from this run, or the estimate.
func Expected(c Check, measured map[string]time.Duration) time.Duration {
	if d, ok := measured[c.Key()]; ok {
		return d
	}
	return c.Estimate()
}

func clamp(n int) int { return min(max(n, 1), 3) }

var (
	forbidden = map[string]bool{"publish": true, "deploy": true, "push": true, "release": true, "upload": true}
	dangerous = regexp.MustCompile(`\b(npm publish|yarn publish|pnpm publish|twine upload|cargo publish|git push|docker push|gh release|terraform apply|kubectl apply|helm upgrade)\b`)
	wordSplit = regexp.MustCompile(`[^a-z0-9]+`)
	spaces    = regexp.MustCompile(`\s+`)
	fileExt   = regexp.MustCompile(`\.(py|js|jsx|ts|tsx|mjs|cjs|go|rs|rb|java|kt|sh|bats|toml|json|ya?ml|cfg|ini)$`)
)

// Confirm checks an agent's proposal against the files in dir. A check that
// fails here never runs.
func Confirm(dir string, c Check) error {
	if len(c.Args) == 0 || c.Args[0] == "" {
		return fmt.Errorf("empty command")
	}
	if !filepath.IsLocal(filepath.FromSlash(c.Source)) {
		return fmt.Errorf("source %q is outside the repository", c.Source)
	}
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(c.Source)))
	if err != nil {
		return fmt.Errorf("source file %s does not exist", c.Source)
	}
	source := string(b)

	var prefix []string // the command without file arguments
	inPrefix := true
	for i, a := range c.Args {
		if isPath(a) {
			file, _, _ := strings.Cut(a, "::")
			if !filepath.IsLocal(filepath.FromSlash(file)) {
				return fmt.Errorf("%s is outside the repository", a)
			}
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(file))); err != nil {
				return fmt.Errorf("%s does not exist", file)
			}
			inPrefix = inPrefix && i == 0
		} else {
			for _, w := range wordSplit.Split(strings.ToLower(a), -1) {
				if forbidden[w] {
					return fmt.Errorf("%q looks like a publish or deploy command", c.Command())
				}
			}
		}
		if inPrefix {
			prefix = append(prefix, a)
		}
	}
	if dangerous.MatchString(c.Command()) {
		return fmt.Errorf("%q looks like a publish or deploy command", c.Command())
	}
	switch filepath.Base(c.Args[0]) {
	case "sh", "bash", "zsh", "cmd", "powershell", "pwsh":
		if len(c.Args) < 2 || strings.HasPrefix(c.Args[1], "-") || strings.HasPrefix(c.Args[1], "/") {
			return fmt.Errorf("inline shell commands are not allowed")
		}
	}

	if body, ok, isRunner := script(c.Args, c.Source, source); isRunner {
		if !ok {
			return fmt.Errorf("%s does not define %q", c.Source, c.Command())
		}
		if dangerous.MatchString(body) {
			return fmt.Errorf("%q publishes or deploys", c.Command())
		}
		return nil
	}
	if standard(c.Args, c.Source) {
		return nil
	}
	if strings.Contains(spaces.ReplaceAllString(source, " "), strings.Join(prefix, " ")) {
		return nil
	}
	return fmt.Errorf("%s does not contain %q", c.Source, strings.Join(prefix, " "))
}

func isPath(a string) bool {
	if strings.HasPrefix(a, "-") || strings.HasPrefix(a, "@") || strings.Contains(a, "...") || strings.Contains(a, "=") {
		return false
	}
	file, _, _ := strings.Cut(a, "::")
	return strings.Contains(file, "/") || fileExt.MatchString(file)
}

// script resolves commands that name a script or target in another file.
func script(args []string, file, source string) (body string, ok, isRunner bool) {
	// Checks run from the repository root, so only root files define their scripts.
	switch args[0] {
	case "npm":
		if file != "package.json" {
			return "", false, true
		}
		name := ""
		if len(args) >= 2 && (args[1] == "test" || args[1] == "t") {
			name = "test"
		} else if len(args) >= 3 && (args[1] == "run" || args[1] == "run-script") {
			name = args[2]
		}
		body, ok = manifest.NodeScripts(source)[name]
		return body, ok, true
	case "make":
		if strings.Contains(file, "/") {
			return "", false, true
		}
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "-") {
				continue
			}
			m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(a) + `[ \t]*:[^=\n]*(?:\n\t.*)*`).FindString(source)
			return m, m != "", true
		}
		return "", false, true
	}
	return "", false, false
}

// standard accepts the usual commands of a language when its manifest is the source.
func standard(args []string, source string) bool {
	command := strings.Join(args, " ") + " "
	starts := func(options ...string) bool {
		return slices.ContainsFunc(options, func(o string) bool { return strings.HasPrefix(command, o+" ") })
	}
	switch base := filepath.Base(source); {
	case base == "pyproject.toml" || base == "setup.py" || base == "setup.cfg" || strings.HasPrefix(base, "requirements"):
		return starts("pytest", "python -m pytest", "python3 -m pytest", "python -m unittest", "python3 -m unittest")
	case base == "go.mod":
		return starts("go test", "go vet", "go build")
	case base == "Cargo.toml":
		return starts("cargo test", "cargo check", "cargo build", "cargo clippy", "cargo fmt")
	}
	return false
}

// Failing test names, as printed by common test runners.
var failurePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?m)^(?:FAILED|ERROR) (\S+)`),            // pytest
	regexp.MustCompile(`(?m)^(?:FAIL|ERROR): (\S+ \(\S+\))`),     // unittest
	regexp.MustCompile(`(?m)^\s*--- FAIL: (\S+)`),                // go test
	regexp.MustCompile(`(?m)^\s*(?:✕|✖|×|●) (.+?)(?: \(.*\))?$`), // jest, vitest, node
	regexp.MustCompile(`(?m)^\s*not ok \d+ -? ?(.+)$`),           // TAP
	regexp.MustCompile(`(?m)^test (\S+) \.\.\. FAILED`),          // cargo
}

// Failures extracts failing test names from output.
func Failures(output string) []string {
	var out []string
	for _, p := range failurePatterns {
		for _, m := range p.FindAllStringSubmatch(output, -1) {
			if !slices.Contains(out, m[1]) {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// NewFailures returns failing tests that did not fail on the original commit.
// known is false when the output does not name individual tests.
func NewFailures(now, before string) (added []string, known bool) {
	a, b := Failures(now), Failures(before)
	if len(a) == 0 || len(b) == 0 {
		return nil, false
	}
	for _, n := range a {
		if !slices.Contains(b, n) {
			added = append(added, n)
		}
	}
	return added, true
}

var volatile = regexp.MustCompile(`0x[0-9a-fA-F]+|\d+(\.\d+)?`)

// Signature reduces a failure to something comparable across attempts, ignoring
// timings, addresses and line numbers.
func Signature(r Result) string {
	names := Failures(r.Output)
	if len(names) > 0 {
		sort.Strings(names)
		return r.Check.Key() + strings.Join(names, "|")
	}
	return r.Check.Key() + volatile.ReplaceAllString(r.Output, "#")
}

// Touches reports whether any changed file is covered by the check. A check that
// lists nothing is assumed to cover everything.
func (c Check) Touches(changed []string) bool {
	if len(c.Covers) == 0 {
		return len(changed) > 0
	}
	for _, f := range changed {
		for _, cover := range c.Covers {
			cover = strings.TrimSuffix(strings.TrimPrefix(cover, "./"), "/")
			if cover == "" || cover == "." || f == cover || strings.HasPrefix(f, cover+"/") {
				return true
			}
		}
	}
	return false
}
