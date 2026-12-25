package run

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jiaxinnns/otto/internal/agent"
	"github.com/jiaxinnns/otto/internal/workflow"
)

// These tests run the real workflow on temporary Git repositories. Only the
// coding agent, the human and GitHub are replaced.

type obj = map[string]any

// world is a set of repositories under the fake owner "acme".
type world struct {
	t     *testing.T
	root  string // developer's folder with one clone per repository
	bare  string // stands in for github.com/acme
	ghLog string
	human *human
	fake  *fake
}

func newWorld(t *testing.T) *world {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh and make")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, root: filepath.Join(base, "code"), bare: filepath.Join(base, "github"), ghLog: filepath.Join(base, "gh.log")}
	w.human = &human{t: t}
	w.fake = &fake{t: t, count: map[string]int{}, on: map[string]func(*call) any{}}

	w.write(filepath.Join(base, "gitconfig"), fmt.Sprintf(
		"[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n[url %q]\n\tinsteadOf = https://github.com/acme/\n", w.bare+"/"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(base, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	bin := filepath.Join(base, "bin")
	w.write(filepath.Join(bin, "gh"), `#!/bin/sh
echo "$*" >> "$OTTO_TEST_GH_LOG"
case "$1 $2" in
"repo view") echo WRITE ;;
"search code") echo '[]' ;;
"pr create")
	while [ $# -gt 0 ]; do
		case "$1" in --repo) repo=$2 ;; --body-file) body=$2 ;; esac
		shift
	done
	echo "https://github.com/$repo/pull/1" ;;
"pr edit") cp "$5" "$OTTO_TEST_GH_LOG.$(echo "$3" | tr / -)" ;;
esac
`)
	if err := os.Chmod(filepath.Join(bin, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OTTO_TEST_GH_LOG", w.ghLog)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return w
}

func (w *world) write(path, text string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) git(dir string, args ...string) string {
	w.t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo creates acme/<name> with one commit and clones it into the developer's folder.
func (w *world) repo(name string, files map[string]string) string {
	w.t.Helper()
	bare := filepath.Join(w.bare, name+".git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.git(bare, "init", "--quiet", "--bare")
	dir := filepath.Join(w.root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.git(dir, "init", "--quiet")
	for f, text := range files {
		w.write(filepath.Join(dir, f), text)
	}
	w.git(dir, "add", "-A")
	w.git(dir, "commit", "--quiet", "-m", "Initial")
	w.git(dir, "remote", "add", "origin", "https://github.com/acme/"+name)
	w.git(dir, "push", "--quiet", "origin", "main")
	return dir
}

// run executes one task in acme/<name>.
func (w *world) run(name string) (*Run, error) {
	w.t.Helper()
	r := New(Options{Dir: filepath.Join(w.root, name), Goal: "Do the task", Worker: w.fake, Reviewer: w.fake,
		Human: w.human, RunsDir: filepath.Join(filepath.Dir(w.root), "runs")})
	err := r.Execute(context.Background())
	return r, err
}

func (w *world) gh() string { b, _ := os.ReadFile(w.ghLog); return string(b) }

// pushed returns a file from the branch Otto pushed, or "" if there is none.
func (w *world) pushed(r *Run, name, file string) string {
	c := exec.Command("git", "show", "otto/"+r.ID+":"+file)
	c.Dir = filepath.Join(w.bare, name+".git")
	out, _ := c.Output()
	return string(out)
}

func (w *world) report(r *Run) string {
	b, err := os.ReadFile(r.ReportPath())
	if err != nil {
		w.t.Fatal(err)
	}
	return string(b)
}

// fake is a scripted agent. Each stage has a harmless default answer.
type fake struct {
	t     *testing.T
	count map[string]int
	on    map[string]func(*call) any // by stage
	log   []string
}

type call struct {
	agent.Request
	t    *testing.T
	Repo string // short name, such as "lib"
	N    int    // how often this stage ran for this repository, from 1
}

func (c *call) write(file, text string) {
	c.t.Helper()
	p := filepath.Join(c.Dir, file)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func (f *fake) Name() string { return "fake" }

func (f *fake) Run(_ context.Context, req agent.Request) (agent.Result, error) {
	repo := strings.TrimPrefix(filepath.Base(filepath.Dir(req.Dir)), "acme-")
	f.count[repo+" "+req.Stage]++
	f.log = append(f.log, repo+" "+req.Stage)
	c := &call{Request: req, t: f.t, Repo: repo, N: f.count[repo+" "+req.Stage]}
	var answer any
	if h := f.on[req.Stage]; h != nil {
		answer = h(c)
	}
	if answer == nil {
		answer = defaults(req.Stage)
	}
	if err, ok := answer.(error); ok {
		return agent.Result{}, err
	}
	b, err := json.Marshal(answer)
	return agent.Result{Output: b, SessionID: "session-" + repo, Usage: agent.Usage{Calls: 1}}, err
}

func defaults(stage string) any {
	switch stage {
	case "assess":
		return assessment("low")
	case "plan":
		return plan("src")
	case "implement", "repair":
		return obj{"title": "Do the task", "summary": "Did it.", "notes": []string{}}
	case "impact":
		return obj{"changes": []obj{}, "search_terms": []string{}}
	case "links":
		return obj{"links": []obj{}}
	case "checks":
		return obj{"checks": []obj{}}
	case "review":
		return obj{"findings": []obj{}, "more_testing": false, "risks": []string{}}
	}
	return nil
}

func assessment(level string) obj {
	return obj{"scope": level, "complexity": "low", "consequence": "low", "uncertainty": "low", "reasons": []string{}, "questions": []string{}}
}

func plan(paths ...string) obj {
	return obj{"summary": "A plan", "steps": []string{"Change it"}, "expected_paths": paths, "test_ideas": []string{},
		"public_interface_change": false, "new_dependency": false}
}

func check(repo, command, source, kind string, relevance int) obj {
	return obj{"repo": "acme/" + repo, "name": command, "args": strings.Fields(command), "source_file": source, "kind": kind,
		"relevance": relevance, "risk": 2, "covers": []string{}, "needs": ""}
}

func checks(list ...obj) obj { return obj{"checks": list} }

// changed makes impact analysis report a breaking change to one name.
func changed(name string) obj {
	return obj{"changes": []obj{{"name": name, "kind": "function", "breaking": true, "description": "changed"}}, "search_terms": []string{name}}
}

func link(repo, action, file string) obj {
	return obj{"repo": "acme/" + repo, "action": action, "confidence": "confirmed", "goal": "Adapt to the change",
		"evidence": []obj{{"file": file, "line": 1, "why": "uses it"}}}
}

func links(list ...obj) obj { return obj{"links": list} }

// human gives scripted answers. With none left, it behaves like a missing terminal.
type human struct {
	t         *testing.T
	decisions []workflow.Decision
	choices   []workflow.Choice
	approvals []string // what was shown
	reasons   []string
	accept    []bool
	lines     []string
}

func (h *human) Ask(_ context.Context, _ string, q []string) ([]string, error) {
	return nil, workflow.ErrNeedsHuman
}

func (h *human) Approve(_ context.Context, repo, details string) (workflow.Decision, string, error) {
	h.approvals = append(h.approvals, repo+"\n"+details)
	if len(h.decisions) == 0 {
		return 0, "", workflow.ErrNeedsHuman
	}
	d := h.decisions[0]
	h.decisions = h.decisions[1:]
	return d, "please change it", nil
}

func (h *human) Escalate(_ context.Context, repo, reason string, canAccept bool) (workflow.Choice, error) {
	h.reasons = append(h.reasons, repo+": "+reason)
	h.accept = append(h.accept, canAccept)
	if len(h.choices) == 0 {
		return 0, workflow.ErrNeedsHuman
	}
	c := h.choices[0]
	h.choices = h.choices[1:]
	return c, nil
}

func (h *human) Progress(repo string, stage workflow.State, message string) {
	line := fmt.Sprintf("[%s] %s %s", repo, stage, message)
	h.lines = append(h.lines, line)
	h.t.Log(line)
}
