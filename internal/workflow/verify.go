package workflow

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jiaxinnns/otto/internal/agent"
	"github.com/jiaxinnns/otto/internal/candidate"
	"github.com/jiaxinnns/otto/internal/gitops"
	"github.com/jiaxinnns/otto/internal/impact"
	"github.com/jiaxinnns/otto/internal/manifest"
	"github.com/jiaxinnns/otto/internal/proc"
	"github.com/jiaxinnns/otto/internal/risk"
	"github.com/jiaxinnns/otto/internal/verify"
)

const (
	noteBudget   = "not run: time budget used up"
	checkTimeout = 10 * time.Minute
)

type preparedEnv struct {
	key string
	env *candidate.Env
	err error
}

// target is one repository at one commit with chosen upstream versions.
type target struct {
	repo string
	dir  string
	sha  string
	ups  []*candidate.Upstream
}

func (e *Engine) verify(ctx context.Context, t *RepoTask) (State, error) {
	if err := e.discover(ctx, t); err != nil {
		return "", err
	}
	own, err := e.ownTarget(ctx, t, false)
	if err != nil {
		return "", err
	}
	if _, err := e.environment(ctx, own); err != nil {
		return e.setupFailed(ctx, t, err)
	}
	delete(t.Results, setupCheck(t).Key())

	var mandatory, optional []verify.Check
	for _, c := range t.checks {
		if c.Mandatory(t.Repo.Name) {
			mandatory = append(mandatory, c)
		} else {
			optional = append(optional, c)
		}
	}
	slices.SortStableFunc(mandatory, func(a, b verify.Check) int {
		return slices.Index(verify.Kinds, a.Kind) - slices.Index(verify.Kinds, b.Kind)
	})

	var failed []verify.Result
	for _, c := range mandatory {
		r, err := e.check(ctx, t, c, checkTimeout, false)
		if err != nil {
			return "", err
		}
		if r.Status == verify.Failed {
			failed = append(failed, r)
		}
	}
	t.verified = t.HeadSHA
	if len(failed) == 0 {
		if failed, err = e.optional(ctx, t, optional); err != nil {
			return "", err
		}
	}
	e.recordUpstreams(t)
	if len(failed) > 0 {
		return e.failed(ctx, t, failed)
	}
	t.signature, t.repeats = "", 0
	return Review, nil
}

func (t *RepoTask) budgetTier() risk.Tier {
	tier := t.Tier
	ups := t.budgetUps
	if t.impactFailed || slices.ContainsFunc(t.Links, func(l impact.Link) bool { return l.Confidence == "possible" && l.Action != impact.None }) {
		ups++
	}
	for range ups {
		tier = tier.Up()
	}
	return tier
}

// optional runs ranked checks until the time budget is used or one fails.
func (e *Engine) optional(ctx context.Context, t *RepoTask, checks []verify.Check) ([]verify.Result, error) {
	remaining := t.budgetTier().Budget()
	for _, c := range verify.Rank(checks, t.measured) {
		if r, ok := t.Results[c.Key()]; !ok || !e.current(ctx, t, r) {
			if verify.Expected(c, t.measured) > remaining {
				t.Results[c.Key()] = verify.Result{Check: c, Status: verify.Skipped, Commit: t.HeadSHA, Note: noteBudget}
				continue
			}
		}
		start := time.Now()
		r, err := e.check(ctx, t, c, max(checkTimeout, remaining), true)
		if err != nil {
			return nil, err
		}
		remaining -= time.Since(start)
		if r.Status == verify.Failed {
			t.budgetUps++
			return []verify.Result{r}, nil
		}
	}
	return nil, nil
}

// current reports whether an earlier result still holds.
func (e *Engine) current(ctx context.Context, t *RepoTask, r verify.Result) bool {
	if r.Status == verify.Failed || r.Status == verify.Skipped {
		return false
	}
	for repo, sha := range t.upstreamHeads() {
		if r.With[repo] != sha {
			return false
		}
	}
	if r.Commit == t.HeadSHA {
		return true
	}
	if r.Check.Mandatory(t.Repo.Name) || r.Check.Repo != t.Repo.Name {
		return false
	}
	since, err := gitops.Changes(ctx, t.WorkDir(), r.Commit, t.HeadSHA)
	if err != nil {
		return false
	}
	var paths []string
	for _, c := range since {
		paths = append(paths, c.Path)
	}
	return !r.Check.Touches(paths)
}

func (t *RepoTask) upstreamHeads() map[string]string {
	m := map[string]string{}
	for _, u := range t.Ups {
		m[u.Repo.Name] = u.HeadSHA
	}
	return m
}

// check runs one check, unless an earlier result still holds, and classifies it.
func (e *Engine) check(ctx context.Context, t *RepoTask, c verify.Check, timeout time.Duration, reuse bool) (verify.Result, error) {
	if r, ok := t.Results[c.Key()]; ok && (reuse || r.Commit == t.HeadSHA) && e.current(ctx, t, r) {
		return r, nil
	}
	r := verify.Result{Check: c, Commit: t.HeadSHA, With: t.upstreamHeads()}
	save := func(s verify.Status, note string) (verify.Result, error) {
		r.Status, r.Note = s, note
		t.Results[c.Key()] = r
		e.say(t, "%-11s %s (%s) %s", s, c.Command(), c.Repo, note)
		return r, nil
	}
	if c.Needs != "" {
		return save(verify.Skipped, "needs "+c.Needs)
	}
	downstream := c.Repo != t.Repo.Name
	now, err := e.targetFor(ctx, t, c, false)
	if err != nil {
		return r, err
	}
	res, env, err := e.execute(ctx, t, now, c, timeout, "")
	var setup *candidate.SetupError
	if errors.As(err, &setup) {
		return save(verify.Skipped, "environment could not be prepared: "+clip(setup.Error(), 300))
	}
	if err != nil {
		return r, err
	}
	r.Duration, r.Output, r.Log = res.Duration, proc.Tail(res.Output(), maxOutput), e.lastLog(t)
	t.measured[c.Key()] = res.Duration

	if res.OK() {
		if downstream && c.IsTest() {
			ok, why := env.Proven(ctx, now.dir, t.Repo.Name)
			if !ok {
				return save(verify.Unverified, why)
			}
			return save(verify.Passed, "with the candidate: "+why)
		}
		for _, u := range now.ups {
			if ok, _ := env.Proven(ctx, now.dir, u.Repo); ok && c.IsTest() {
				r.Note = "used the candidate of " + u.Repo
				t.provenWith(u.Repo, u.SHA)
			}
		}
		return save(verify.Passed, r.Note)
	}

	if res.TimedOut {
		return save(verify.Failed, "timed out")
	}
	again, _, err := e.execute(ctx, t, now, c, timeout, "-rerun")
	if err != nil {
		return r, err
	}
	if again.OK() {
		return save(verify.Flaky, "failed once, then passed unchanged")
	}

	// Compare with the original commits of this repository and its upstreams.
	base, err := e.targetFor(ctx, t, c, true)
	if err != nil {
		return r, err
	}
	if verify.Confirm(base.dir, c) != nil {
		return save(verify.Failed, "") // the check or its test files are new
	}
	before, _, err := e.execute(ctx, t, base, c, timeout, "-original")
	if errors.As(err, &setup) {
		return save(verify.Failed, "could not be compared with the original commit")
	}
	if err != nil {
		return r, err
	}
	if before.OK() {
		return save(verify.Failed, "")
	}
	added, known := verify.NewFailures(res.Output(), before.Output())
	switch {
	case len(added) > 0:
		return save(verify.Failed, "new failures: "+strings.Join(added, ", "))
	case known:
		return save(verify.PreExisting, "the same tests fail on the original commit")
	}
	return save(verify.PreExisting, "also fails on the original commit; new problems in its output cannot be told apart")
}

func (e *Engine) execute(ctx context.Context, t *RepoTask, tg target, c verify.Check, timeout time.Duration, suffix string) (proc.Result, *candidate.Env, error) {
	env, err := e.environment(ctx, tg)
	if err != nil {
		return proc.Result{}, nil, err
	}
	env.Reset()
	e.calls++
	log := filepath.Join(t.logDir(), fmt.Sprintf("%03d-check-%s%s.log", e.calls, c.Kind, suffix))
	r, err := proc.Run(ctx, proc.Cmd{Dir: tg.dir, Args: c.Args, Env: env.Vars, Timeout: timeout, LogPath: log})
	if err != nil && ctx.Err() == nil {
		// For example, the program is not installed.
		return proc.Result{Code: 127, Stderr: err.Error()}, env, nil
	}
	return r, env, err
}

func (e *Engine) lastLog(t *RepoTask) string {
	files, _ := filepath.Glob(filepath.Join(t.logDir(), fmt.Sprintf("%03d-check-*", e.calls)))
	if len(files) == 0 {
		return ""
	}
	return files[0]
}

// Targets and environments.

func (e *Engine) targetFor(ctx context.Context, t *RepoTask, c verify.Check, original bool) (target, error) {
	if c.Repo == t.Repo.Name {
		return e.ownTarget(ctx, t, original)
	}
	r, err := e.Finder.Get(ctx, c.Repo)
	if err != nil {
		return target{}, err
	}
	up, err := e.upstream(ctx, t, original, nil)
	if err != nil {
		return target{}, err
	}
	name := "verify"
	if original {
		name = "base"
	}
	dir := filepath.Join(e.Folder(r.Name), name)
	return target{repo: r.Name, dir: dir, sha: r.BaseSHA, ups: []*candidate.Upstream{up}}, r.Snapshot(ctx, dir, r.BaseSHA)
}

func (e *Engine) ownTarget(ctx context.Context, t *RepoTask, original bool) (target, error) {
	tg := target{repo: t.Repo.Name, dir: filepath.Join(t.Folder, "verify"), sha: t.HeadSHA}
	if original {
		tg.dir, tg.sha = filepath.Join(t.Folder, "base"), t.Repo.BaseSHA
	}
	for _, u := range t.Ups {
		up, err := e.upstream(ctx, u, original, nil)
		if err != nil {
			return tg, err
		}
		tg.ups = append(tg.ups, up)
	}
	return tg, t.Repo.Snapshot(ctx, tg.dir, tg.sha)
}

// upstream makes a disposable copy of a task's repository, and of everything it
// depends on in this run.
func (e *Engine) upstream(ctx context.Context, t *RepoTask, original bool, seen []string) (*candidate.Upstream, error) {
	sha := t.HeadSHA
	if original {
		sha = t.Repo.BaseSHA
	}
	u := &candidate.Upstream{Repo: t.Repo.Name, SHA: sha, Dir: filepath.Join(t.Folder, "snap-"+sha[:10])}
	if _, err := os.Stat(u.Dir); err != nil {
		if err := t.Repo.Snapshot(ctx, u.Dir, sha); err != nil {
			return nil, err
		}
	}
	seen = append(seen, t.Repo.Name)
	for _, next := range t.Ups {
		if slices.Contains(seen, next.Repo.Name) {
			continue
		}
		up, err := e.upstream(ctx, next, original, seen)
		if err != nil {
			return nil, err
		}
		u.Ups = append(u.Ups, up)
	}
	return u, nil
}

// environment prepares a target's dependencies, reusing the last result while
// its manifests and upstream commits stay the same.
func (e *Engine) environment(ctx context.Context, tg target) (*candidate.Env, error) {
	key := manifestHash(tg.dir) + upstreamKey(tg.ups)
	if p, ok := e.envs[tg.dir]; ok && p.key == key {
		return p.env, p.err
	}
	logs := filepath.Join(filepath.Dir(tg.dir), "logs")
	env, err := candidate.Prepare(ctx, tg.dir, tg.dir+"-tools", logs, tg.ups)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if e.envs == nil {
		e.envs = map[string]preparedEnv{}
	}
	e.envs[tg.dir] = preparedEnv{key: key, env: env, err: err}
	return env, err
}

func upstreamKey(ups []*candidate.Upstream) string {
	var b strings.Builder
	for _, u := range ups {
		b.WriteString(u.Repo + "@" + u.SHA + "(" + upstreamKey(u.Ups) + ")")
	}
	return b.String()
}

func manifestHash(dir string) string {
	h := sha256.New()
	entries, _ := os.ReadDir(dir)
	for _, en := range entries {
		n := en.Name()
		if manifest.IsManifest(n) || strings.HasPrefix(n, "setup.") || risk.Generated(n) {
			b, _ := os.ReadFile(filepath.Join(dir, n))
			fmt.Fprintf(h, "%s %d\n", n, len(b))
			h.Write(b)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func setupCheck(t *RepoTask) verify.Check {
	return verify.Check{Repo: t.Repo.Name, Name: "Install dependencies", Args: []string{"install", "dependencies"}, Kind: "build", Relevance: 3, Risk: 3}
}

// setupFailed handles a repository whose own dependencies cannot be installed.
func (e *Engine) setupFailed(ctx context.Context, t *RepoTask, cause error) (State, error) {
	var setup *candidate.SetupError
	if !errors.As(cause, &setup) {
		return "", cause
	}
	e.say(t, "could not prepare the test environment: %s", oneLine(setup.Error()))
	r := verify.Result{Check: setupCheck(t), Status: verify.Failed, Commit: t.HeadSHA, With: t.upstreamHeads(), Output: setup.Error()}
	base, err := e.ownTarget(ctx, t, true)
	if err != nil {
		return "", err
	}
	_, baseErr := e.environment(ctx, base)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	t.verified = t.HeadSHA
	e.recordUpstreams(t)
	if baseErr != nil {
		r.Note = "also fails on the original commit, so no check could run"
		t.Results[r.Check.Key()] = r
		t.escalation = Escalation{Reason: "Dependencies cannot be installed, even without this change, so nothing could be tested.\n" + clip(setup.Error(), 1500),
			Resume: Verify, CanAccept: t.HasChanges()}
		delete(e.envs, filepath.Join(t.Folder, "verify")) // "try again" should really try
		return Escalate, nil
	}
	t.Results[r.Check.Key()] = r
	return e.failed(ctx, t, []verify.Result{r})
}

// Discovery.

func (e *Engine) discover(ctx context.Context, t *RepoTask) error {
	files, err := t.changedPaths(ctx)
	if err != nil {
		return err
	}
	dirs := map[string]string{t.Repo.Name: t.WorkDir()}
	var read []string
	repos := fmt.Sprintf("%s in folder %s (the changed repository)\n", t.Repo.Name, t.WorkDir())
	for _, l := range t.Links {
		if l.Action != impact.Test {
			continue // edited repositories are tested by their own task
		}
		r, err := e.Finder.Get(ctx, l.Repo)
		if err != nil {
			return err
		}
		dir, err := e.scan(ctx, r)
		if err != nil {
			return err
		}
		dirs[l.Repo] = dir
		read = append(read, dir)
		repos += fmt.Sprintf("%s in folder %s (uses the change; to test: %s)\n", l.Repo, dir, l.Goal)
	}
	key := strings.Join(files, "\n") + "\x00" + repos
	if t.checksKey == key {
		return nil
	}
	e.say(t, "finding checks")
	var answer struct {
		Checks []verify.Check `json:"checks"`
	}
	if _, err := e.call(ctx, t, e.Worker, agent.Request{Stage: "checks", Prompt: checksPrompt(t, repos, files), Schema: checksSchema, ReadDirs: read}, &answer); err != nil {
		return err
	}
	t.checks, t.checksKey = nil, key
	seen := map[string]bool{}
	for _, c := range answer.Checks {
		dir, ok := dirs[c.Repo]
		if !ok || seen[c.Key()] {
			continue
		}
		seen[c.Key()] = true
		if err := verify.Confirm(dir, c); err != nil {
			t.Warn("Proposed check rejected: %q in %s: %v", c.Command(), c.Repo, err)
			continue
		}
		t.checks = append(t.checks, c)
	}
	for k, r := range t.Results { // forget results for checks that no longer exist
		if !seen[k] && r.Check.Kind != "" {
			delete(t.Results, k)
		}
	}
	if !slices.ContainsFunc(t.checks, func(c verify.Check) bool { return c.Repo == t.Repo.Name && c.IsTest() }) {
		t.Warn("No runnable tests were found in %s.", t.Repo.Name)
	}
	return nil
}

// Results.

// provenWith remembers that a passing test used an upstream candidate.
func (t *RepoTask) provenWith(repo, sha string) { t.proven()[repo] = sha }

func (t *RepoTask) proven() map[string]string {
	if t.provenUps == nil {
		t.provenUps = map[string]string{}
	}
	return t.provenUps
}

// recordUpstreams notes which upstream commits this task was tested against.
func (e *Engine) recordUpstreams(t *RepoTask) {
	for name, sha := range t.upstreamHeads() {
		t.TestedWith[name] = sha
	}
}

// Compatibility describes, per upstream, whether a passing test really used it.
func (t *RepoTask) Compatibility() map[string]verify.Status {
	out := map[string]verify.Status{}
	for name, sha := range t.upstreamHeads() {
		out[name] = verify.Unverified
		if t.proven()[name] == sha {
			out[name] = verify.Passed
		}
	}
	return out
}

// failed decides which repository a failure belongs to.
func (e *Engine) failed(ctx context.Context, t *RepoTask, failed []verify.Result) (State, error) {
	var text strings.Builder
	var signatures []string
	t.feedback = nil
	crossRepo := len(t.Ups) > 0
	for _, r := range failed {
		crossRepo = crossRepo || r.Check.Repo != t.Repo.Name
		message := fmt.Sprintf("In %s, `%s` failed. %s\n%s", r.Check.Repo, r.Check.Command(), r.Note, r.Output)
		fmt.Fprintf(&text, "%s\n\n", message)
		t.feedback = append(t.feedback, Finding{Source: "Check: " + r.Check.Name, Blocking: true, Message: message})
		signatures = append(signatures, verify.Signature(r))
	}
	if sig := strings.Join(signatures, "\n"); sig == t.signature {
		t.repeats++
	} else {
		t.signature, t.repeats = sig, 0
	}
	if !crossRepo {
		return Repair, nil
	}

	names := []string{t.Repo.Name}
	for _, u := range t.Ups {
		names = append(names, u.Repo.Name)
	}
	for _, r := range failed {
		if !slices.Contains(names, r.Check.Repo) {
			names = append(names, r.Check.Repo)
		}
	}
	diff, err := gitops.Diff(ctx, t.WorkDir(), t.Repo.BaseSHA, t.HeadSHA)
	if err != nil {
		return "", err
	}
	var d struct {
		Repo string `json:"repo_to_change"`
		Why  string `json:"explanation"`
	}
	if _, err := e.call(ctx, t, e.Worker, agent.Request{Stage: "diagnose", Prompt: diagnosePrompt(t, names, text.String(), diff), Schema: diagnoseSchema}, &d); err != nil {
		return "", err
	}
	e.say(t, "%s has to change: %s", d.Repo, oneLine(d.Why))
	if d.Repo == t.Repo.Name || !slices.Contains(names, d.Repo) {
		t.feedback = append(t.feedback, Finding{Source: "Diagnosis", Message: d.Why})
		return Repair, nil
	}
	if slices.ContainsFunc(t.Ups, func(u *RepoTask) bool { return u.Repo.Name == d.Repo }) {
		t.WaitingOn = d.Repo
		t.UpFinding = Finding{Source: "Problem found while testing " + t.Repo.Name, Blocking: true, Message: d.Why + "\n\n" + clip(text.String(), maxOutput)}
		return Waiting, nil
	}

	// The consumer has to adapt, so it becomes a repository to edit.
	for i := range t.Links {
		if t.Links[i].Repo == d.Repo {
			t.Links[i].Action = impact.Edit
			t.Links[i].Goal = d.Why
		}
	}
	t.checks = slices.DeleteFunc(t.checks, func(c verify.Check) bool { return c.Repo == d.Repo })
	for k, r := range t.Results {
		if r.Check.Repo == d.Repo {
			r.Status, r.Note = verify.Skipped, "handled by the task for "+d.Repo
			t.Results[k] = r
		}
	}
	t.checksKey = "" // links changed
	t.feedback, t.signature, t.repeats = nil, "", 0
	return Verify, nil
}
