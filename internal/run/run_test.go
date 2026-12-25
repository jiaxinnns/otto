package run

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jiaxinnns/otto/internal/agent"
	"github.com/jiaxinnns/otto/internal/verify"
	"github.com/jiaxinnns/otto/internal/workflow"
)

// simple is a repository whose check passes when src/value contains "good".
var simple = map[string]string{
	"src/value": "good\n",
	"Makefile":  "check:\n\tgrep -q good src/value\n",
}

func simpleCheck(c *call) any { return checks(check(c.Repo, "make check", "Makefile", "unit", 3)) }

func has(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("missing %q in:\n%s", p, text)
		}
	}
}

func TestSmallTaskCreatesDraftPR(t *testing.T) {
	w := newWorld(t)
	dir := w.repo("app", simple)
	w.write(filepath.Join(dir, "src/value"), "uncommitted work\n")
	w.fake.on["checks"] = simpleCheck
	w.fake.on["implement"] = func(c *call) any {
		c.write("src/value", "good and new\n")
		c.write("node_modules/x/index.js", "installed")
		return nil
	}
	r, err := w.run("app")
	if err != nil {
		t.Fatal(err)
	}
	if got := w.pushed(r, "app", "src/value"); got != "good and new\n" {
		t.Errorf("pushed %q", got)
	}
	if w.pushed(r, "app", "node_modules/x/index.js") != "" {
		t.Error("committed node_modules")
	}
	has(t, w.gh(), "pr create --repo acme/app --draft --base main --head otto/"+r.ID)
	has(t, w.report(r), "https://github.com/acme/app/pull/1", "`make check` | acme/app | Passed", "uncommitted changes")

	// The developer's checkout is untouched and nothing is left behind.
	if b, _ := os.ReadFile(filepath.Join(dir, "src/value")); string(b) != "uncommitted work\n" {
		t.Error("changed the developer's checkout")
	}
	if got := w.git(dir, "branch", "--show-current"); got != "main" {
		t.Errorf("checkout is on %s", got)
	}
	if got := w.git(dir, "worktree", "list"); strings.Contains(got, "\n") {
		t.Errorf("worktrees left behind:\n%s", got)
	}
}

func TestHighRiskNeedsApproval(t *testing.T) {
	setup := func(t *testing.T, decisions ...workflow.Decision) (*world, *Run, error) {
		w := newWorld(t)
		w.repo("app", simple)
		w.human.decisions = decisions
		w.fake.on["checks"] = simpleCheck
		w.fake.on["plan"] = func(*call) any { return plan("src/auth/login.go") }
		w.fake.on["implement"] = func(c *call) any { c.write("src/auth/login.go", "x"); return nil }
		r, err := w.run("app")
		return w, r, err
	}
	t.Run("no terminal", func(t *testing.T) {
		w, _, err := setup(t)
		if !errors.Is(err, workflow.ErrNeedsHuman) {
			t.Fatalf("got %v", err)
		}
		if slices.Contains(w.fake.log, "app implement") || strings.Contains(w.gh(), "pr create") {
			t.Error("continued without approval")
		}
	})
	t.Run("rejected", func(t *testing.T) {
		w, _, err := setup(t, workflow.Rejected)
		if !errors.Is(err, ErrStopped) || strings.Contains(w.gh(), "pr create") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("changed, then approved", func(t *testing.T) {
		w, _, err := setup(t, workflow.ChangePlan, workflow.Approved)
		if err != nil || w.fake.count["app plan"] != 2 || w.fake.count["app implement"] != 1 {
			t.Fatalf("got %v, %v", err, w.fake.count)
		}
	})
}

func TestGrowthNeedsApprovalAfterImplementation(t *testing.T) {
	w := newWorld(t)
	w.repo("app", simple)
	w.fake.on["checks"] = simpleCheck
	w.fake.on["implement"] = func(c *call) any { c.write("db/migrations/1.sql", "drop table x"); return nil }
	_, err := w.run("app")
	if !errors.Is(err, workflow.ErrNeedsHuman) || len(w.human.approvals) != 1 {
		t.Fatalf("got %v, approvals %v", err, w.human.approvals)
	}
	has(t, w.human.approvals[0], "database migration", "db/migrations/1.sql")
}

func TestRepairFixesFailure(t *testing.T) {
	w := newWorld(t)
	w.repo("app", simple)
	w.fake.on["checks"] = simpleCheck
	w.fake.on["implement"] = func(c *call) any { c.write("src/value", "bad\n"); return nil }
	w.fake.on["repair"] = func(c *call) any {
		if c.SessionID != "session-app" {
			t.Errorf("repair used session %q", c.SessionID)
		}
		has(t, c.Prompt, "make check")
		c.write("src/value", "good again\n")
		return nil
	}
	r, err := w.run("app")
	if err != nil || r.Tasks[0].Repairs != 1 || w.pushed(r, "app", "src/value") != "good again\n" {
		t.Fatalf("got %v, %d repairs", err, r.Tasks[0].Repairs)
	}
}

func TestRepairsAreBounded(t *testing.T) {
	setup := func(t *testing.T, vary bool, choices ...workflow.Choice) (*world, *Run, error) {
		w := newWorld(t)
		w.repo("app", map[string]string{"src/value": "good\n", "Makefile": "check:\n\t@grep good src/value || (cat src/value; exit 1)\n"})
		w.human.choices = choices
		w.fake.on["checks"] = simpleCheck
		w.fake.on["implement"] = func(c *call) any { c.write("src/value", "bad\n"); return nil }
		w.fake.on["repair"] = func(c *call) any {
			text := "still bad " + strings.Repeat("!", c.N) + "\n"
			if !vary {
				text = "bad\n"
				c.write("src/other", strings.Repeat("x", c.N))
			}
			c.write("src/value", text)
			return nil
		}
		r, err := w.run("app")
		return w, r, err
	}
	t.Run("different failures stop after three", func(t *testing.T) {
		_, r, err := setup(t, true)
		if !errors.Is(err, workflow.ErrNeedsHuman) || r.Tasks[0].Repairs != 3 {
			t.Fatalf("got %v after %d", err, r.Tasks[0].Repairs)
		}
	})
	t.Run("the same failure stops after two", func(t *testing.T) {
		_, r, err := setup(t, false)
		if !errors.Is(err, workflow.ErrNeedsHuman) || r.Tasks[0].Repairs != 2 {
			t.Fatalf("got %v after %d", err, r.Tasks[0].Repairs)
		}
	})
	t.Run("a human grants one at a time", func(t *testing.T) {
		w, r, _ := setup(t, true, workflow.TryAgain)
		if r.Tasks[0].Repairs != 4 || len(w.human.reasons) != 2 {
			t.Fatalf("%d repairs, %d escalations", r.Tasks[0].Repairs, len(w.human.reasons))
		}
	})
	t.Run("accepted failures are reviewed and reported", func(t *testing.T) {
		w, r, err := setup(t, true, workflow.AcceptFailures)
		if !errors.Is(err, ErrAccepted) || w.fake.count["app review"] != 1 {
			t.Fatalf("got %v, %v", err, w.fake.count)
		}
		has(t, w.report(r), "Unresolved failures", "Check failed: make check", "https://github.com/acme/app/pull/1")
	})
}

func TestReviewFindingsAreRepaired(t *testing.T) {
	w := newWorld(t)
	w.repo("app", simple)
	w.fake.on["checks"] = simpleCheck
	w.fake.on["implement"] = func(c *call) any { c.write("src/value", "good\nbug\n"); return nil }
	w.fake.on["review"] = func(c *call) any {
		if !strings.Contains(c.Prompt, "+bug") {
			return nil
		}
		return obj{"findings": []obj{{"blocking": true, "file": "src/value", "line": 2, "message": "a bug"}}, "more_testing": false, "risks": []string{}}
	}
	w.fake.on["repair"] = func(c *call) any { has(t, c.Prompt, "a bug"); c.write("src/value", "good\nfixed\n"); return nil }
	r, err := w.run("app")
	if err != nil || w.fake.count["app review"] != 2 || r.Tasks[0].Repairs != 1 {
		t.Fatalf("got %v, %v", err, w.fake.count)
	}
}

func TestFailureClassification(t *testing.T) {
	w := newWorld(t)
	w.repo("app", map[string]string{
		"src/value": "good\n",
		"Makefile": "broken:\n\t@echo 'FAILED old_test'; exit 1\n" +
			"worse:\n\t@echo 'FAILED old_test'; if grep -q new src/value; then echo 'FAILED new_test'; fi; exit 1\n" +
			"flaky:\n\t@if [ -e node_modules/ran ]; then exit 0; fi; mkdir -p node_modules; touch node_modules/ran; exit 1\n",
	})
	w.human.choices = []workflow.Choice{workflow.AcceptFailures}
	w.fake.on["checks"] = func(*call) any {
		return checks(check("app", "make broken", "Makefile", "unit", 3), check("app", "make worse", "Makefile", "unit", 3), check("app", "make flaky", "Makefile", "unit", 3))
	}
	w.fake.on["implement"] = func(c *call) any { c.write("src/value", "new\n"); return nil }
	r, err := w.run("app")
	if !errors.Is(err, ErrAccepted) {
		t.Fatal(err)
	}
	want := map[string]verify.Status{"make broken": verify.PreExisting, "make worse": verify.Failed, "make flaky": verify.Flaky}
	for _, res := range r.Tasks[0].Results {
		if res.Status != want[res.Check.Command()] {
			t.Errorf("%s: %s (%s)", res.Check.Command(), res.Status, res.Note)
		}
	}
}

func TestAgentMisbehaviour(t *testing.T) {
	t.Run("read-only edits and own commits are undone", func(t *testing.T) {
		w := newWorld(t)
		w.repo("app", simple)
		w.fake.on["checks"] = simpleCheck
		w.fake.on["plan"] = func(c *call) any {
			if c.N == 1 {
				c.write("sneaky", "x")
			}
			return nil
		}
		w.fake.on["implement"] = func(c *call) any {
			c.write("src/value", "good and new\n")
			w.git(c.Dir, "checkout", "--quiet", "-b", "elsewhere")
			w.git(c.Dir, "commit", "--quiet", "-am", "agent commit")
			return nil
		}
		r, err := w.run("app")
		if err != nil || w.pushed(r, "app", "sneaky") != "" || w.pushed(r, "app", "src/value") != "good and new\n" {
			t.Fatalf("got %v", err)
		}
		log := w.git(filepath.Join(w.bare, "app.git"), "log", "--format=%s", "otto/"+r.ID)
		if log != "Do the task\nInitial" {
			t.Errorf("history: %q", log)
		}
	})
	t.Run("invalid answers never pass", func(t *testing.T) {
		w := newWorld(t)
		w.repo("app", simple)
		w.fake.on["checks"] = simpleCheck
		w.fake.on["implement"] = func(c *call) any { c.write("src/value", "good and new\n"); return nil }
		w.fake.on["review"] = func(*call) any { return obj{"verdict": "looks great"} }
		_, err := w.run("app")
		if !errors.Is(err, workflow.ErrNeedsHuman) || w.fake.count["app review"] != 2 || strings.Contains(w.gh(), "pr create") {
			t.Fatalf("got %v, %v", err, w.fake.count)
		}
	})
	t.Run("a rejected login stops at once", func(t *testing.T) {
		w := newWorld(t)
		w.repo("app", simple)
		w.fake.on["assess"] = func(*call) any { return fmt.Errorf("%w: run login", agent.ErrLogin) }
		if _, err := w.run("app"); !errors.Is(err, agent.ErrLogin) || w.fake.count["app assess"] != 1 {
			t.Fatalf("got %v, %v", err, w.fake.count)
		}
	})
}

func TestCommitHookRejectionIsRepaired(t *testing.T) {
	w := newWorld(t)
	dir := w.repo("app", simple)
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	w.write(hook, "#!/bin/sh\nif grep -q tabs src/value; then echo 'no tabs allowed'; exit 1; fi\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	w.fake.on["checks"] = simpleCheck
	w.fake.on["implement"] = func(c *call) any { c.write("src/value", "good tabs\n"); return nil }
	w.fake.on["repair"] = func(c *call) any {
		has(t, c.Prompt, "no tabs allowed")
		c.write("src/value", "good spaces\n")
		return nil
	}
	r, err := w.run("app")
	if err != nil || w.pushed(r, "app", "src/value") != "good spaces\n" {
		t.Fatal(err)
	}
}

// chain creates lib <- app <- scripts. app imports the lib npm package and
// scripts calls app's command. Neither is published anywhere.
func chain(w *world) {
	w.repo("lib", map[string]string{
		"package.json": `{"name":"acme-lib","version":"1.0.0","main":"index.js","scripts":{"test":"node test.js"}}`,
		"index.js":     "exports.greet = () => 'old';\n",
		"test.js":      "require('assert').ok(require('./index.js'));\n",
	})
	w.repo("app", map[string]string{
		"package.json": `{"name":"acme-app","version":"1.0.0","bin":{"acme-app":"cli.js"},"dependencies":{"acme-lib":"^1.0.0"},"scripts":{"test":"node test.js"}}`,
		"cli.js":       "#!/usr/bin/env node\nconsole.log(require('acme-lib').greet());\n",
		"test.js":      "require('assert').equal(require('acme-lib').greet(), 'old');\n",
		".gitignore":   "node_modules\n",
	})
	w.repo("scripts", map[string]string{"Makefile": "check:\n\tacme-app | grep -q new\n", "run.sh": "acme-app\n"})
	w.fake.on["implement"] = func(c *call) any {
		switch c.Repo {
		case "lib":
			c.write("index.js", "exports.greet = () => 'new';\n")
		case "app":
			c.write("test.js", "require('assert').equal(require('acme-lib').greet(), 'new');\n")
		case "scripts":
			c.write("run.sh", "acme-app # updated\n")
		}
		return nil
	}
	w.fake.on["plan"] = func(*call) any { return plan(".") }
	w.fake.on["impact"] = func(c *call) any { return changed("acme-" + c.Repo) }
	w.fake.on["checks"] = func(c *call) any {
		if c.Repo == "scripts" {
			return checks(check("scripts", "make check", "Makefile", "integration", 3))
		}
		return checks(check(c.Repo, "npm test", "package.json", "unit", 3))
	}
}

func TestChangeSpreadsAcrossThreeRepositories(t *testing.T) {
	w := newWorld(t)
	chain(w)
	w.fake.on["links"] = func(c *call) any {
		switch c.Repo {
		case "lib":
			return links(link("app", "edit", "package.json"))
		case "app":
			return links(link("scripts", "edit", "run.sh"))
		}
		return nil
	}
	r, err := w.run("lib")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Tasks) != 3 || len(w.human.approvals) != 0 {
		t.Fatalf("%d tasks, approvals %v", len(r.Tasks), w.human.approvals)
	}
	for _, task := range r.Tasks[1:] {
		for up, status := range task.Compatibility() {
			if status != verify.Passed {
				t.Errorf("%s with %s: %s", task.Repo.Name, up, status)
			}
		}
	}
	gh := w.gh()
	lib, app, scripts := strings.Index(gh, "create --repo acme/lib"), strings.Index(gh, "create --repo acme/app"), strings.Index(gh, "create --repo acme/scripts")
	if lib < 0 || app < lib || scripts < app {
		t.Errorf("wrong publishing order:\n%s", gh)
	}
	body, err := os.ReadFile(w.ghLog + ".https:--github.com-acme-app-pull-1")
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(body), "1. acme/lib: https://github.com/acme/lib/pull/1", "2. acme/app: this pull request", "3. acme/scripts: https://", "Compatibility with acme/lib")
	if strings.Contains(w.pushed(r, "app", "package.json"), "file:") {
		t.Error("the candidate override reached the pull request")
	}
}

func TestDownstreamTestsMustUseTheCandidate(t *testing.T) {
	w := newWorld(t)
	chain(w)
	w.write(filepath.Join(w.root, "scripts", "Makefile"), "check:\n\tacme-app | grep -q old\nidle:\n\ttrue\n")
	w.git(filepath.Join(w.root, "scripts"), "commit", "--quiet", "-am", "More checks")
	w.git(filepath.Join(w.root, "scripts"), "push", "--quiet", "origin", "main")
	w.fake.on["implement"] = func(c *call) any {
		c.write("cli.js", "#!/usr/bin/env node\nconsole.log('old but improved');\n")
		return nil
	}
	w.fake.on["links"] = func(*call) any { return links(link("scripts", "test", "run.sh")) }
	w.fake.on["checks"] = func(*call) any {
		return checks(check("scripts", "make check", "Makefile", "integration", 2), check("scripts", "make idle", "Makefile", "integration", 2))
	}
	// app itself depends on an unpublished lib, so give it none here.
	w.write(filepath.Join(w.root, "app", "package.json"), `{"name":"acme-app","version":"1.0.0","bin":"cli.js"}`)
	w.git(filepath.Join(w.root, "app"), "commit", "--quiet", "-am", "No dependencies")
	w.git(filepath.Join(w.root, "app"), "push", "--quiet", "origin", "main")

	r, err := w.run("app")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]verify.Status{}
	for _, res := range r.Tasks[0].Results {
		got[res.Check.Command()] = res.Status
	}
	if got["make check"] != verify.Passed || got["make idle"] != verify.Unverified {
		t.Fatalf("got %v", got)
	}
}

func TestUpstreamIsReopenedWhenItIsWrong(t *testing.T) {
	w := newWorld(t)
	chain(w)
	w.fake.on["links"] = func(c *call) any {
		if c.Repo == "lib" {
			return links(link("app", "edit", "package.json"))
		}
		return nil
	}
	base := w.fake.on["implement"]
	w.fake.on["implement"] = func(c *call) any {
		if c.Repo == "lib" {
			c.write("index.js", "exports.greet = () => 'typo';\n")
			return nil
		}
		return base(c)
	}
	w.fake.on["diagnose"] = func(*call) any { return obj{"repo_to_change": "acme/lib", "explanation": "greet returns a typo"} }
	w.fake.on["repair"] = func(c *call) any {
		if c.Repo != "lib" {
			t.Errorf("repaired %s", c.Repo)
		}
		has(t, c.Prompt, "greet returns a typo")
		c.write("index.js", "exports.greet = () => 'new';\n")
		return nil
	}
	r, err := w.run("lib")
	if err != nil || len(r.Tasks) != 2 || r.Tasks[0].Repairs != 1 || r.Tasks[1].Repairs != 0 {
		t.Fatalf("got %v, %v", err, w.fake.log)
	}
	if r.Tasks[1].TestedWith["acme/lib"] != r.Tasks[0].HeadSHA {
		t.Error("app was not retested with the repaired lib")
	}
}

func TestDependencyCycleEnds(t *testing.T) {
	w := newWorld(t)
	files := map[string]string{"src/value": "good\n", "Makefile": simple["Makefile"], "README.md": "uses cycle_name\n"}
	w.repo("one", files)
	w.repo("two", files)
	other := map[string]string{"one": "two", "two": "one"}
	w.fake.on["checks"] = simpleCheck
	w.fake.on["impact"] = func(*call) any { return changed("cycle_name") }
	w.fake.on["links"] = func(c *call) any { return links(link(other[c.Repo], "edit", "README.md")) }
	edit := func(c *call) any {
		c.write("src/value", fmt.Sprintf("good %s %d\n", c.Stage, c.N))
		return nil
	}
	w.fake.on["implement"], w.fake.on["repair"] = edit, edit
	r, err := w.run("one")
	if err != nil || len(r.Tasks) != 2 {
		t.Fatalf("got %v, %v", err, w.fake.log)
	}
	if n := r.Tasks[0].Repairs + r.Tasks[1].Repairs; n != 1 {
		t.Errorf("%d repairs, want the one that closes the cycle", n)
	}
}

func TestRepositoryLimit(t *testing.T) {
	w := newWorld(t)
	files := map[string]string{"src/value": "good\n", "Makefile": simple["Makefile"], "README.md": "uses shared_name\n"}
	var all []obj
	for i := range 7 {
		name := fmt.Sprintf("r%d", i)
		w.repo(name, files)
		if i > 0 {
			all = append(all, link(name, "edit", "README.md"))
		}
	}
	w.fake.on["checks"] = simpleCheck
	w.fake.on["impact"] = func(c *call) any {
		if c.Repo == "r0" {
			return changed("shared_name")
		}
		return nil
	}
	w.fake.on["links"] = func(*call) any { return links(all...) }
	w.fake.on["implement"] = func(c *call) any { c.write("src/value", "good and new\n"); return nil }
	r, err := w.run("r0")
	if err != nil || len(r.Tasks) != MaxRepos {
		t.Fatalf("got %v, %d tasks", err, len(r.Tasks))
	}
	has(t, w.report(r), "Unresolved: acme/r5", "Unresolved: acme/r6")
}

func TestLinksWithoutEvidenceAreIgnored(t *testing.T) {
	w := newWorld(t)
	w.repo("one", simple)
	w.repo("two", map[string]string{"README.md": "uses shared_name\n"})
	w.fake.on["checks"] = simpleCheck
	w.fake.on["impact"] = func(*call) any { return changed("shared_name") }
	w.fake.on["links"] = func(*call) any { return links(link("two", "edit", "no/such/file"), link("ghost", "edit", "README.md")) }
	w.fake.on["implement"] = func(c *call) any { c.write("src/value", "good and new\n"); return nil }
	r, err := w.run("one")
	if err != nil || len(r.Tasks) != 1 {
		t.Fatalf("got %v, %d tasks", err, len(r.Tasks))
	}
	has(t, w.report(r), "without valid evidence", "acme/ghost")
}
