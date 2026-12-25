// Package risk turns agent scores and file changes into a risk tier. The agent
// supplies scores; the rules here can raise the tier but never lower it.
package risk

import (
	"fmt"
	"path"
	"strings"
	"time"
	"unicode"
)

// Tier decides how much planning, approval and testing a change gets.
type Tier int

// The tiers, from least to most oversight.
const (
	Low Tier = iota
	Medium
	High
)

func (t Tier) String() string { return [...]string{"low", "medium", "high"}[t] }

// Budget is the time allowed for optional checks.
func (t Tier) Budget() time.Duration {
	return [...]time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute}[t]
}

// Up returns the next higher tier, stopping at High.
func (t Tier) Up() Tier { return min(t+1, High) }

// Parse reads a level from an agent answer that the schema already checked.
func Parse(s string) Tier {
	switch s {
	case "low":
		return Low
	case "medium":
		return Medium
	}
	return High
}

// Thresholds. These are starting values to tune during evaluation.
const (
	highFiles, highLines     = 30, 1500
	mediumFiles, mediumLines = 10, 400
	// MaxUnplanned is how many files outside an approved plan are tolerated.
	MaxUnplanned = 5
)

// Input is everything the rules look at.
type Input struct {
	Scope, Complexity, Consequence Tier
	Paths                          []string
	Lines                          int // zero while planning
	PublicInterface                bool
	NewDependency                  bool
}

// Assess returns the tier and the reasons that raised it.
func Assess(in Input) (Tier, []string) {
	tier := max(in.Scope, in.Complexity, in.Consequence)
	var reasons []string
	raise := func(to Tier, why string) {
		reasons = append(reasons, why)
		tier = max(tier, to)
	}
	seen := map[string]bool{}
	files := 0
	for _, p := range in.Paths {
		if Generated(p) {
			continue
		}
		files++
		if why := sensitive(p); why != "" && !seen[why] {
			seen[why] = true
			raise(High, fmt.Sprintf("%s (%s)", why, p))
		}
	}
	switch {
	case files > highFiles || in.Lines > highLines:
		raise(High, fmt.Sprintf("large change: %d files, %d lines", files, in.Lines))
	case files > mediumFiles || in.Lines > mediumLines:
		raise(Medium, fmt.Sprintf("sizeable change: %d files, %d lines", files, in.Lines))
	}
	if in.PublicInterface {
		raise(Medium, "public interface changed or removed")
	}
	if in.NewDependency {
		raise(Medium, "new third-party dependency")
	}
	return tier, reasons
}

var (
	authWords      = set("auth", "oauth", "oauth2", "authn", "authz", "authentication", "authorization", "permission", "permissions", "crypto", "cryptography", "encryption", "secret", "secrets", "credential", "credentials", "password", "passwords", "login", "jwt", "rbac")
	migrationWords = set("migration", "migrations", "migrate", "alembic")
	infraDirs      = set("terraform", "k8s", "kubernetes", "helm", "ansible", "deploy", "deployment", "infra", "infrastructure", ".circleci", ".buildkite")
	infraFiles     = set("dockerfile", "jenkinsfile", ".gitlab-ci.yml", ".travis.yml", "azure-pipelines.yml", "docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml")
)

func sensitive(p string) string {
	clean := path.Clean(filepathToSlash(p))
	for _, w := range words(clean) {
		if authWords[w] {
			return "authentication, permissions or secrets"
		}
		if migrationWords[w] {
			return "database migration"
		}
	}
	lower := strings.ToLower(clean)
	if strings.HasPrefix(lower, ".github/workflows/") || infraFiles[path.Base(lower)] || path.Ext(lower) == ".tf" {
		return "CI, deployment or infrastructure config"
	}
	for _, dir := range strings.Split(path.Dir(lower), "/") {
		if infraDirs[dir] {
			return "CI, deployment or infrastructure config"
		}
	}
	return ""
}

// words splits a path on punctuation and camelCase, so "author.py" does not
// match "auth" but "userAuth.ts" does.
func words(p string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = nil
		}
	}
	prevLower := false
	for _, r := range p {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			prevLower = false
			continue
		}
		if unicode.IsUpper(r) && prevLower {
			flush()
		}
		prevLower = unicode.IsLower(r) || unicode.IsDigit(r)
		cur = append(cur, r)
	}
	flush()
	return out
}

var lockfiles = set("package-lock.json", "yarn.lock", "pnpm-lock.yaml", "poetry.lock", "uv.lock", "pipfile.lock", "cargo.lock", "go.sum", "composer.lock", "gemfile.lock")

// Generated reports whether a file is ignored when measuring a change's size.
func Generated(p string) bool {
	base := strings.ToLower(path.Base(filepathToSlash(p)))
	return lockfiles[base] || strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".snap") ||
		strings.HasSuffix(base, ".pb.go") || strings.HasSuffix(base, "_pb2.py") || strings.Contains(base, ".generated.")
}

// Unplanned returns the changed files that no expected path covers. An expected
// path can be a file, a folder or a glob.
func Unplanned(expected, changed []string) []string {
	var out []string
next:
	for _, c := range changed {
		if Generated(c) {
			continue
		}
		for _, e := range expected {
			e = strings.TrimSuffix(strings.TrimPrefix(filepathToSlash(e), "./"), "/")
			e = strings.TrimSuffix(e, "/**")
			if e == "." || c == e || strings.HasPrefix(c, e+"/") {
				continue next
			}
			if ok, err := path.Match(e, c); err == nil && ok {
				continue next
			}
		}
		out = append(out, c)
	}
	return out
}

func filepathToSlash(p string) string { return strings.ReplaceAll(p, `\`, "/") }

func set(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, i := range items {
		m[i] = true
	}
	return m
}
