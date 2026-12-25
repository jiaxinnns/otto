package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jiaxinnns/otto/internal/agent"
	"github.com/jiaxinnns/otto/internal/gitops"
	"github.com/jiaxinnns/otto/internal/impact"
	"github.com/jiaxinnns/otto/internal/manifest"
	"github.com/jiaxinnns/otto/internal/risk"
	"github.com/jiaxinnns/otto/internal/verify"
)

// ErrNeedsHuman means a decision is required but nobody can answer.
var ErrNeedsHuman = errors.New("human input is needed, but there is no terminal")

// Decision is a human's answer to an approval request.
type Decision int

// Approval answers.
const (
	Approved Decision = iota
	ChangePlan
	Rejected
)

// Choice is a human's answer to an escalation.
type Choice int

// Escalation answers.
const (
	TryAgain Choice = iota
	AcceptFailures
	StopTask
)

// Human answers questions. Implementations return ErrNeedsHuman without a terminal.
type Human interface {
	Ask(ctx context.Context, repo string, questions []string) ([]string, error)
	Approve(ctx context.Context, repo, details string) (Decision, string, error)
	Escalate(ctx context.Context, repo, reason string, canAccept bool) (Choice, error)
	// Progress prints one line about a stage.
	Progress(repo string, stage State, message string)
}

// Engine runs the stages. One engine serves a whole run.
type Engine struct {
	Worker   agent.Agent // assessment, planning, implementation and impact
	Reviewer agent.Agent
	Human    Human
	Finder   *impact.Finder
	Folder   func(repo string) string // run folder for a repository
	Usage    agent.Usage

	calls int
	envs  map[string]preparedEnv
}

// StageFunc runs one stage and returns the state to move to.
type StageFunc func(ctx context.Context, t *RepoTask) (State, error)

func (e *Engine) stage(s State) StageFunc {
	return map[State]StageFunc{
		Assess: e.assess, Plan: e.plan, Approve: e.approve, Implement: e.implement, Impact: e.impact,
		Verify: e.verify, Review: e.review, Repair: e.repair, Escalate: e.escalate,
	}[s]
}

// Drive moves a task until it is Ready, Waiting or Stopped.
func (e *Engine) Drive(ctx context.Context, t *RepoTask) error {
	for t.State != Ready && t.State != Waiting && t.State != Stopped {
		from := t.State
		next, err := e.stage(from)(ctx, t)
		var failed *agentError
		if errors.As(err, &failed) {
			t.escalation = Escalation{Reason: failed.Error(), Resume: from}
			next, err = Escalate, nil
		}
		if err != nil {
			return err
		}
		if next == Ready {
			if err := readyGate(t); err != nil {
				return err
			}
		}
		if err := t.Move(next); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) say(t *RepoTask, format string, args ...any) {
	e.Human.Progress(t.Repo.Name, t.State, fmt.Sprintf(format, args...))
}

// WorkDir is the worktree the agent edits.
func (t *RepoTask) WorkDir() string { return filepath.Join(t.Folder, "work") }

func (t *RepoTask) logDir() string { return filepath.Join(t.Folder, "logs") }

// agentError means an agent call failed twice.
type agentError struct {
	stage string
	err   error
}

func (a *agentError) Error() string {
	return fmt.Sprintf("the %s call failed twice: %v", a.stage, a.err)
}

// call runs an agent, validates its answer into out and retries once.
func (e *Engine) call(ctx context.Context, t *RepoTask, ag agent.Agent, req agent.Request, out any) (agent.Result, error) {
	var last error
	for range 2 {
		e.calls++
		req.Dir = t.WorkDir()
		req.LogPath = filepath.Join(t.logDir(), fmt.Sprintf("%03d-%s-%s.log", e.calls, req.Stage, ag.Name()))
		res, err := ag.Run(ctx, req)
		e.Usage.Add(res.Usage)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if errors.Is(err, agent.ErrLogin) {
			return res, err
		}
		if !req.CanEdit {
			dirty, derr := gitops.Discard(ctx, t.WorkDir(), t.Branch, t.HeadSHA)
			if derr != nil {
				return res, derr
			}
			if dirty && err == nil {
				err = errors.New("the agent changed files during a read-only step")
			}
		}
		if err == nil {
			err = req.Schema.Decode(res.Output, out)
		}
		if err == nil {
			return res, nil
		}
		last = err
		e.say(t, "%s call failed: %v", req.Stage, err)
	}
	return agent.Result{}, &agentError{stage: req.Stage, err: last}
}

// Start creates the worktree for a new task.
func (e *Engine) Start(ctx context.Context, t *RepoTask) error {
	if err := os.MkdirAll(t.logDir(), 0o755); err != nil {
		return err
	}
	return t.Repo.AddBranchWorktree(ctx, t.WorkDir(), t.Branch)
}

func (e *Engine) assess(ctx context.Context, t *RepoTask) (State, error) {
	e.say(t, "reading the task and the code")
	if _, err := e.call(ctx, t, e.Worker, agent.Request{Stage: "assess", Prompt: assessPrompt(t), Schema: assessSchema}, &t.Assessment); err != nil {
		return "", err
	}
	a := t.Assessment
	if risk.Parse(a.Uncertainty) == risk.High && len(a.Questions) > 0 {
		answers, err := e.Human.Ask(ctx, t.Repo.Name, a.Questions)
		if err != nil {
			return "", err
		}
		t.Goal += "\n\nAnswers from the developer:"
		for i, q := range a.Questions {
			t.Goal += fmt.Sprintf("\n- %s %s", q, answers[i])
		}
	} else {
		for _, q := range a.Questions {
			t.Warn("Open question, not blocking: %s", q)
		}
	}
	t.Tier, t.RiskReasons = risk.Assess(t.riskInput(nil, 0, false, false))
	e.say(t, "%s risk", t.Tier)
	return Plan, nil
}

func (t *RepoTask) riskInput(paths []string, lines int, public, dependency bool) risk.Input {
	return risk.Input{
		Scope: risk.Parse(t.Assessment.Scope), Complexity: risk.Parse(t.Assessment.Complexity),
		Consequence: risk.Parse(t.Assessment.Consequence),
		Paths:       paths, Lines: lines, PublicInterface: public, NewDependency: dependency,
	}
}

func (e *Engine) plan(ctx context.Context, t *RepoTask) (State, error) {
	upstream, dirs, err := e.upstreamDiffs(ctx, t)
	if err != nil {
		return "", err
	}
	var p PlanDoc
	if _, err := e.call(ctx, t, e.Worker, agent.Request{Stage: "plan", Prompt: planPrompt(t, upstream), Schema: planSchema, ReadDirs: dirs}, &p); err != nil {
		return "", err
	}
	t.Plan, t.replan = p, ""
	t.Tier, t.RiskReasons = risk.Assess(t.riskInput(p.ExpectedPaths, 0, p.Interface, p.Dependency))
	e.say(t, "%s risk, %d steps", t.Tier, len(p.Steps))
	if t.Tier == risk.High {
		return Approve, nil
	}
	if t.Tier == risk.Medium {
		for i, s := range p.Steps {
			e.say(t, "  %d. %s", i+1, s)
		}
	}
	return Implement, nil
}

func (e *Engine) approve(ctx context.Context, t *RepoTask) (State, error) {
	var b strings.Builder
	files, err := t.changedPaths(ctx)
	if err != nil {
		return "", err
	}
	if len(files) > 0 {
		b.WriteString("The change grew beyond what was approved or first assessed.\n")
	}
	fmt.Fprintf(&b, "%s\n\nRisk: %s\n%s", t.Plan.Summary, t.Tier, bullets(slices.Concat(t.RiskReasons, t.Assessment.Reasons)))
	b.WriteString("Steps:\n")
	for i, s := range t.Plan.Steps {
		fmt.Fprintf(&b, "  %d. %s\n", i+1, s)
	}
	if len(files) > 0 {
		fmt.Fprintf(&b, "Changed files:\n%sThe code is in %s\n", bullets(files), t.WorkDir())
	} else {
		fmt.Fprintf(&b, "Expected files:\n%s", bullets(t.Plan.ExpectedPaths))
	}
	decision, comment, err := e.Human.Approve(ctx, t.Repo.Name, b.String())
	if err != nil {
		return "", err
	}
	switch decision {
	case Approved:
		t.Approved = true
		if len(files) > 0 && !t.redo {
			t.Plan.ExpectedPaths = append(t.Plan.ExpectedPaths, files...) // growth up to here is approved
			return Verify, nil
		}
		return Implement, nil
	case ChangePlan:
		t.replan, t.redo = comment, len(files) > 0
		t.Approved = false
		return Plan, nil
	}
	t.Warn("Stopped: the plan was rejected.")
	return Stopped, nil
}

func (t *RepoTask) changedPaths(ctx context.Context) ([]string, error) {
	changes, err := gitops.Changes(ctx, t.WorkDir(), t.Repo.BaseSHA, t.HeadSHA)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(changes))
	for i, c := range changes {
		paths[i] = c.Path
	}
	return paths, nil
}

// upstreamDiffs describes what changed in the repositories this task depends on.
func (e *Engine) upstreamDiffs(ctx context.Context, t *RepoTask) (text string, dirs []string, err error) {
	var b strings.Builder
	for _, u := range t.Ups {
		diff, err := gitops.Diff(ctx, u.WorkDir(), u.Repo.BaseSHA, u.HeadSHA)
		if err != nil {
			return "", nil, err
		}
		fmt.Fprintf(&b, "%s: %s\nIts new version is in %s\n%s\n\n", u.Repo.Name, u.Summary, u.WorkDir(), clip(diff, maxDiff/2))
		dirs = append(dirs, u.WorkDir())
	}
	return b.String(), dirs, nil
}

type work struct {
	Title   string   `json:"title"`
	Summary string   `json:"summary"`
	Notes   []string `json:"notes"`
}

func (e *Engine) implement(ctx context.Context, t *RepoTask) (State, error) {
	e.say(t, "writing code with %s", e.Worker.Name())
	upstream, dirs, err := e.upstreamDiffs(ctx, t)
	if err != nil {
		return "", err
	}
	var w work
	res, err := e.call(ctx, t, e.Worker, agent.Request{Stage: "implement", Prompt: implementPrompt(t, upstream), Schema: workSchema, CanEdit: true, ReadDirs: dirs, SessionID: t.session}, &w)
	if err != nil {
		return "", err
	}
	t.session, t.Title, t.Summary, t.redo = res.SessionID, oneLine(w.Title), w.Summary, false
	for _, n := range w.Notes {
		t.Warn("Implementation note: %s", n)
	}
	if next, err := e.commit(ctx, t, t.Title, w.Summary); next != "" || err != nil {
		return next, err
	}
	if !t.HasChanges() && t.Root {
		t.escalation = Escalation{Reason: "The agent made no changes: " + w.Summary, Resume: Implement}
		return Escalate, nil
	}
	return Impact, nil
}

// commit records the agent's work. A hook rejection leads to a repair.
func (e *Engine) commit(ctx context.Context, t *RepoTask, title, body string) (State, error) {
	if title == "" {
		title = "Update " + t.Repo.Name
	}
	sha, err := gitops.Commit(ctx, t.WorkDir(), t.Branch, t.HeadSHA, title+"\n\n"+body)
	var hook *gitops.ErrHook
	if errors.As(err, &hook) {
		e.say(t, "the repository's commit hooks rejected the change")
		t.feedback = []Finding{{Source: "Commit hook", Blocking: true, Message: hook.Output}}
		return Repair, nil
	}
	if err != nil {
		return "", err
	}
	t.HeadSHA = sha
	return "", nil
}

func oneLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100])
	}
	return s
}

func (e *Engine) impact(ctx context.Context, t *RepoTask) (State, error) {
	if !t.HasChanges() {
		return Verify, nil
	}
	changes, err := gitops.Changes(ctx, t.WorkDir(), t.Repo.BaseSHA, t.HeadSHA)
	if err != nil {
		return "", err
	}
	if t.impactSHA != "" {
		since, err := gitops.Changes(ctx, t.WorkDir(), t.impactSHA, t.HeadSHA)
		if err != nil {
			return "", err
		}
		if !slices.ContainsFunc(since, func(c gitops.FileChange) bool { return !testOrDoc(c.Path) }) {
			t.impactSHA = t.HeadSHA // only tests or docs changed, so the last result holds
			return e.afterImpact(t, changes), nil
		}
	}
	e.say(t, "looking for effects on other repositories")
	err = e.findLinks(ctx, t)
	var failed *agentError
	switch {
	case errors.As(err, &failed):
		t.impactFailed = true
		t.Warn("Impact analysis failed, so effects on other repositories are unknown: %v", failed.err)
	case err != nil:
		return "", err
	default:
		t.impactFailed = false
		t.impactSHA = t.HeadSHA
	}

	paths, lines := make([]string, len(changes)), 0
	for i, c := range changes {
		paths[i] = c.Path
		if !risk.Generated(c.Path) {
			lines += c.Added + c.Removed
		}
	}
	public := t.Interface || (t.impactFailed && t.Plan.Interface)
	// The real diff can raise the planned tier, never lower it.
	if tier, reasons := risk.Assess(t.riskInput(paths, lines, public, newDependency(ctx, t, paths))); tier >= t.Tier {
		t.Tier, t.RiskReasons = tier, reasons
	}
	return e.afterImpact(t, changes), nil
}

// afterImpact asks for approval if the real diff is riskier or larger than what
// was approved.
func (e *Engine) afterImpact(t *RepoTask, changes []gitops.FileChange) State {
	var paths []string
	for _, c := range changes {
		paths = append(paths, c.Path)
	}
	unplanned := risk.Unplanned(t.Plan.ExpectedPaths, paths)
	if t.Tier == risk.High && !t.Approved || t.Approved && len(unplanned) > risk.MaxUnplanned {
		return Approve
	}
	return Verify
}

func (e *Engine) findLinks(ctx context.Context, t *RepoTask) error {
	diff, err := gitops.Diff(ctx, t.WorkDir(), t.Repo.BaseSHA, t.HeadSHA)
	if err != nil {
		return err
	}
	var described struct {
		Changes []Change `json:"changes"`
		Terms   []string `json:"search_terms"`
	}
	if _, err := e.call(ctx, t, e.Worker, agent.Request{Stage: "impact", Prompt: changesPrompt(t, diff), Schema: changesSchema}, &described); err != nil {
		return err
	}
	t.Changes, t.Links = described.Changes, nil
	t.Interface = slices.ContainsFunc(t.Changes, func(c Change) bool { return c.Breaking })
	if len(t.Changes) == 0 {
		e.say(t, "nothing other repositories can notice")
		return nil
	}
	terms := described.Terms
	for _, c := range t.Changes {
		terms = append(terms, c.Name)
	}
	terms = append(terms, manifest.Read(t.WorkDir()).Names()...)
	found, sources, warnings := e.Finder.Find(ctx, t.Repo.Name, terms)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	t.Searched = sources
	for _, w := range warnings {
		t.Warn("%s", w)
	}
	if len(found) == 0 {
		e.say(t, "no other repository mentions the change")
		return nil
	}

	var b strings.Builder
	var dirs []string
	scans := map[string]string{}
	for _, c := range found {
		dir, err := e.scan(ctx, c.Repo)
		if err != nil {
			t.Warn("%s could not be read: %v", c.Repo.Name, err)
			continue
		}
		scans[c.Repo.Name] = dir
		dirs = append(dirs, dir)
		fmt.Fprintf(&b, "%s in folder %s\n", c.Repo.Name, dir)
		for _, m := range c.Matches[:min(len(c.Matches), 25)] {
			fmt.Fprintf(&b, "  %s:%d: %s\n", m.File, m.Line, m.Text)
		}
	}
	var answer struct {
		Links []impact.Link `json:"links"`
	}
	if _, err := e.call(ctx, t, e.Worker, agent.Request{Stage: "links", Prompt: linksPrompt(t, b.String()), Schema: linksSchema, ReadDirs: dirs}, &answer); err != nil {
		return err
	}
	for _, l := range answer.Links {
		dir, known := scans[l.Repo]
		if !known {
			t.Warn("Ignored a link to %s, which was not one of the repositories found.", l.Repo)
			continue
		}
		if l.Action != impact.None {
			if err := impact.CheckLink(l, dir); err != nil {
				t.Warn("Possible effect without valid evidence, not acted on: %v", err)
				continue
			}
			e.say(t, "%s needs: %s (%s)", l.Repo, l.Action, l.Goal)
		}
		t.Links = append(t.Links, l)
	}
	return nil
}

// scan returns a read-only copy of another repository's default branch.
func (e *Engine) scan(ctx context.Context, r *gitops.Repo) (string, error) {
	dir := filepath.Join(e.Folder(r.Name), "scan")
	return dir, r.Snapshot(ctx, dir, r.BaseSHA)
}

func newDependency(ctx context.Context, t *RepoTask, paths []string) bool {
	for _, p := range paths {
		if !manifest.IsManifest(p) {
			continue
		}
		before := manifest.Dependencies(p, gitops.Show(ctx, t.WorkDir(), t.Repo.BaseSHA, p))
		for d := range manifest.Dependencies(p, gitops.Show(ctx, t.WorkDir(), t.HeadSHA, p)) {
			if !before[d] {
				return true
			}
		}
	}
	return false
}

func testOrDoc(p string) bool {
	lower := strings.ToLower(p)
	base := filepath.Base(lower)
	switch filepath.Ext(base) {
	case ".md", ".rst", ".mdx":
		return true
	}
	return strings.HasPrefix(lower, "test/") || strings.HasPrefix(lower, "tests/") || strings.HasPrefix(lower, "docs/") ||
		strings.Contains(lower, "/tests/") || strings.Contains(lower, "/test/") || strings.Contains(lower, "__tests__/") ||
		strings.HasPrefix(base, "test_") || strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.")
}

func (e *Engine) review(ctx context.Context, t *RepoTask) (State, error) {
	if !t.HasChanges() {
		return Ready, nil
	}
	if t.reviewed != t.HeadSHA {
		e.say(t, "independent review with %s", e.Reviewer.Name())
		diff, err := gitops.Diff(ctx, t.WorkDir(), t.Repo.BaseSHA, t.HeadSHA)
		if err != nil {
			return "", err
		}
		var answer struct {
			Findings    []Finding `json:"findings"`
			MoreTesting bool      `json:"more_testing"`
			Risks       []string  `json:"risks"`
		}
		prompt := reviewPrompt(t, diff, t.resultLines(), t.docMatches(ctx))
		if _, err := e.call(ctx, t, e.Reviewer, agent.Request{Stage: "review", Prompt: prompt, Schema: reviewSchema}, &answer); err != nil {
			return "", err
		}
		t.reviewed, t.Findings = t.HeadSHA, answer.Findings
		for i := range t.Findings {
			t.Findings[i].Source = "Review"
		}
		if answer.MoreTesting && len(t.blocking()) == 0 && t.Accepted != t.HeadSHA {
			if t.budgetTier() < risk.High && t.skippedForTime() {
				t.budgetUps++
				e.say(t, "the reviewer asked for more testing: %s", strings.Join(answer.Risks, "; "))
				return Verify, nil
			}
			for _, r := range answer.Risks {
				t.Warn("Risk not covered by the checks that ran: %s", r)
			}
		}
	}
	if blocking := t.blocking(); len(blocking) > 0 && t.Accepted != t.HeadSHA {
		e.say(t, "%d blocking findings", len(blocking))
		t.feedback = blocking
		return Repair, nil
	}
	return Ready, nil
}

func (t *RepoTask) blocking() []Finding {
	var out []Finding
	for _, f := range t.Findings {
		if f.Blocking {
			out = append(out, f)
		}
	}
	return out
}

// docMatches searches documentation for the names that changed.
func (t *RepoTask) docMatches(ctx context.Context) string {
	var terms []string
	for _, c := range t.Changes {
		if len(c.Name) >= 3 {
			terms = append(terms, c.Name)
		}
	}
	matches := gitops.Grep(ctx, t.WorkDir(), t.HeadSHA, terms, "*.md", "*.mdx", "*.rst", "*.txt", "docs/*")
	var b strings.Builder
	for _, m := range matches[:min(len(matches), 60)] {
		fmt.Fprintf(&b, "%s:%d: %s\n", m.File, m.Line, m.Text)
	}
	return b.String()
}

func (e *Engine) repair(ctx context.Context, t *RepoTask) (State, error) {
	if t.Repairs >= t.limit {
		return e.stuck(t, fmt.Sprintf("Still failing after %d repairs.", t.Repairs)), nil
	}
	if t.repeats >= 2 {
		return e.stuck(t, "The same failure came back after two repairs."), nil
	}
	t.Repairs++
	e.say(t, "repair %d of %d", t.Repairs, t.limit)
	before := t.HeadSHA
	var w work
	res, err := e.call(ctx, t, e.Worker, agent.Request{Stage: "repair", Prompt: repairPrompt(t), Schema: workSchema, CanEdit: true, SessionID: t.session}, &w)
	if err != nil {
		return "", err
	}
	t.session, t.Response = res.SessionID, w.Summary
	if t.Title == "" {
		t.Title, t.Summary = oneLine(w.Title), w.Summary
	}
	if next, err := e.commit(ctx, t, oneLine(w.Title), w.Summary); next != "" || err != nil {
		return next, err
	}
	if t.HeadSHA == before {
		t.reviewed = "" // the implementer disagreed, so review again with its reply
	}
	t.feedback = nil
	return Impact, nil
}

func (e *Engine) stuck(t *RepoTask, reason string) State {
	var problems []string
	for _, f := range t.feedback {
		problems = append(problems, f.Source+": "+clip(f.String(), 1500))
	}
	// Accepting is possible only for committed code whose checks ran.
	t.escalation = Escalation{Reason: reason + "\n" + bullets(problems), Resume: Repair, CanAccept: t.HasChanges() && t.verified == t.HeadSHA}
	return Escalate
}

func (e *Engine) escalate(ctx context.Context, t *RepoTask) (State, error) {
	esc := t.escalation
	choice, err := e.Human.Escalate(ctx, t.Repo.Name, esc.Reason, esc.CanAccept)
	if err != nil {
		return "", err
	}
	switch choice {
	case TryAgain:
		if esc.Resume == Repair {
			t.limit, t.repeats = t.Repairs+1, 0
		}
		return esc.Resume, nil
	case AcceptFailures:
		if !esc.CanAccept {
			return "", errors.New("these failures cannot be accepted")
		}
		if _, err := gitops.Discard(ctx, t.WorkDir(), t.Branch, t.HeadSHA); err != nil {
			return "", err
		}
		t.Accepted = t.HeadSHA
		return Review, nil
	}
	t.Warn("Stopped by the developer: %s", oneLine(esc.Reason))
	return Stopped, nil
}

func (t *RepoTask) resultLines() string {
	var out []string
	for _, r := range t.Results {
		out = append(out, fmt.Sprintf("%s: %s [%s] %s", r.Check.Repo, r.Check.Command(), r.Status, r.Note))
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func (t *RepoTask) skippedForTime() bool {
	for _, r := range t.Results {
		if r.Status == verify.Skipped && r.Note == noteBudget {
			return true
		}
	}
	return false
}
