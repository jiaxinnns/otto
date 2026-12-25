// Package run coordinates all repositories in one run: it starts and reopens
// repo tasks, publishes pull requests at the end and writes the report.
package run

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jiaxinnns/otto/internal/agent"
	"github.com/jiaxinnns/otto/internal/gitops"
	"github.com/jiaxinnns/otto/internal/impact"
	"github.com/jiaxinnns/otto/internal/workflow"
)

// MaxRepos limits how many repositories one run may edit, including the root.
const MaxRepos = 5

// Outcomes other than success.
var (
	ErrStopped  = errors.New("stopped")
	ErrAccepted = errors.New("finished with failures you accepted")
	ErrPublish  = errors.New("some pull requests could not be created")
)

// Options configures a run.
type Options struct {
	Dir      string // any folder inside the root repository
	Goal     string
	Worker   agent.Agent
	Reviewer agent.Agent
	Human    workflow.Human
	NoPR     bool   // leave local branches instead of opening pull requests
	RunsDir  string // parent folder for run files
	Notes    []string
}

// Run is one execution of Otto.
type Run struct {
	ID    string
	Dir   string
	Tasks []*workflow.RepoTask // in the order they were started; the first is the root

	opts     Options
	started  time.Time
	engine   *workflow.Engine
	handled  map[string]bool // downstream links already acted on
	reopened map[string]bool // waiting tasks whose upstream has been reopened
}

// New prepares a run without touching the repository.
func New(opts Options) *Run {
	suffix := make([]byte, 2)
	_, _ = rand.Read(suffix) // never fails on supported platforms
	now := time.Now()
	id := fmt.Sprintf("%s-%x", now.Format("20060102-150405"), suffix)
	return &Run{ID: id, Dir: filepath.Join(opts.RunsDir, id), opts: opts, started: now, handled: map[string]bool{}, reopened: map[string]bool{}}
}

func (r *Run) folder(repo string) string {
	return filepath.Join(r.Dir, "repos", strings.NewReplacer("/", "-", `\`, "-").Replace(repo))
}

// Execute carries out the whole run. A report is written even when it fails.
func (r *Run) Execute(ctx context.Context) error {
	err := r.execute(ctx)
	if errors.Is(err, context.Canceled) {
		err = fmt.Errorf("%w by the user", ErrStopped)
	}
	if len(r.Tasks) > 0 {
		if werr := r.writeReport(err); werr != nil && err == nil {
			err = werr
		}
		if err == nil || errors.Is(err, ErrAccepted) {
			r.cleanup()
		}
	}
	return err
}

func (r *Run) execute(ctx context.Context) error {
	root, err := gitops.Open(ctx, r.opts.Dir)
	if err != nil {
		return err
	}
	if root.HasRemote && !root.OnGitHub() && !r.opts.NoPR {
		return errors.New("the origin remote is not on GitHub; use --no-pr to keep the result as a local branch")
	}
	if !root.HasRemote {
		r.opts.NoPR = true
		r.opts.Notes = append(r.opts.Notes, "The repository has no remote, so no pull request was opened.")
	}
	if !r.opts.NoPR {
		if err := gitops.CheckGitHub(ctx); err != nil {
			return err
		}
	}
	if err := root.Prepare(ctx); err != nil {
		return err
	}
	if root.Dirty(ctx) {
		note := "Your checkout has uncommitted changes. They are not part of this run."
		r.opts.Notes = append(r.opts.Notes, note)
		r.opts.Human.Progress(root.Name, workflow.Assess, note)
	}
	finder := &impact.Finder{
		Owner: root.Owner(), Parent: filepath.Dir(root.Dir),
		CloneDir: func(repo string) string { return filepath.Join(r.folder(repo), "clone") },
		Remote:   root.OnGitHub() && gitops.CheckGitHub(ctx) == nil,
	}
	r.engine = &workflow.Engine{Worker: r.opts.Worker, Reviewer: r.opts.Reviewer, Human: r.opts.Human, Finder: finder, Folder: r.folder}

	if _, err := r.start(ctx, root, r.opts.Goal, true); err != nil {
		return err
	}
	if err := r.loop(ctx); err != nil {
		return err
	}
	if r.Tasks[0].State == workflow.Stopped {
		return ErrStopped
	}
	if err := r.publish(ctx); err != nil {
		return err
	}
	for _, t := range r.Tasks {
		if t.State == workflow.Ready && len(t.Unresolved()) > 0 {
			return ErrAccepted
		}
	}
	return nil
}

func (r *Run) start(ctx context.Context, repo *gitops.Repo, goal string, root bool) (*workflow.RepoTask, error) {
	t := workflow.NewTask(repo, r.folder(repo.Name), "otto/"+r.ID, goal, root)
	if err := r.engine.Start(ctx, t); err != nil {
		return nil, err
	}
	r.Tasks = append(r.Tasks, t)
	return t, nil
}

// loop drives tasks until every one is Ready or Stopped. It ends because new
// repositories, repairs and links are all limited.
func (r *Run) loop(ctx context.Context) error {
	for {
		t := r.next()
		if t == nil {
			progressed, err := r.settleWaiting()
			if err != nil {
				return err
			}
			if !progressed {
				return nil
			}
			continue
		}
		if err := r.engine.Drive(ctx, t); err != nil {
			return err
		}
		if t.State != workflow.Ready {
			continue
		}
		if err := r.addDownstream(ctx, t); err != nil {
			return err
		}
		for _, d := range r.Tasks { // retest anything that used an older commit of t
			if d.State == workflow.Ready && d.Stale() {
				if err := d.Retest(); err != nil {
					return err
				}
			}
		}
	}
}

func (r *Run) next() *workflow.RepoTask {
	for _, t := range r.Tasks {
		if t.State != workflow.Ready && t.State != workflow.Waiting && t.State != workflow.Stopped {
			return t
		}
	}
	return nil
}

func (r *Run) find(name string) *workflow.RepoTask {
	for _, t := range r.Tasks {
		if t.Repo.Name == name {
			return t
		}
	}
	return nil
}

// settleWaiting runs when nothing else can: it reopens upstream tasks that must
// change and resumes the tasks that waited for them.
func (r *Run) settleWaiting() (bool, error) {
	var stuck *workflow.RepoTask
	for _, t := range r.Tasks {
		if t.State != workflow.Waiting {
			continue
		}
		name, up := t.Repo.Name, r.find(t.WaitingOn)
		switch {
		case up == nil || up.State == workflow.Stopped:
			delete(r.reopened, name)
			return true, t.EscalateWaiting(t.WaitingOn + " must change, but its task was stopped.")
		case up.State == workflow.Ready && !r.reopened[name]:
			r.reopened[name] = true
			return true, up.Reopen(t.UpFinding)
		case up.State == workflow.Ready:
			delete(r.reopened, name)
			return true, t.Move(workflow.Verify)
		}
		if stuck == nil {
			stuck = t
		}
	}
	if stuck != nil {
		delete(r.reopened, stuck.Repo.Name)
		return true, stuck.EscalateWaiting("This repository and " + stuck.WaitingOn + " are waiting for each other.")
	}
	return false, nil
}

// addDownstream queues repositories that t's impact analysis says must be edited.
func (r *Run) addDownstream(ctx context.Context, t *workflow.RepoTask) error {
	for _, l := range t.Links {
		key := t.Repo.Name + " -> " + l.Repo
		if l.Action != impact.Edit || r.handled[key] {
			continue
		}
		r.handled[key] = true
		if d := r.find(l.Repo); d != nil {
			if err := r.extend(d, t, l); err != nil {
				return err
			}
			continue
		}
		if len(r.Tasks) >= MaxRepos {
			t.Warn("Unresolved: %s needs changes (%s), but the limit of %d repositories was reached.", l.Repo, l.Goal, MaxRepos)
			continue
		}
		repo, err := r.engine.Finder.Get(ctx, l.Repo)
		if err != nil {
			t.Warn("Unresolved: %s needs changes (%s), but could not be opened: %v", l.Repo, l.Goal, err)
			continue
		}
		if !r.opts.NoPR {
			ok := false
			if repo.OnGitHub() {
				if ok, err = gitops.CanWrite(ctx, l.Repo); err != nil {
					t.Warn("Write access to %s could not be checked: %v", l.Repo, err)
				}
			}
			if !ok {
				t.Warn("Unresolved: %s needs changes (%s), but you cannot push to it.", l.Repo, l.Goal)
				continue
			}
		}
		d, err := r.start(ctx, repo, r.downstreamGoal(t, l), false)
		if err != nil {
			return err
		}
		d.Ups = append(d.Ups, t)
		r.opts.Human.Progress(l.Repo, workflow.Assess, "added to this run because of "+t.Repo.Name)
	}
	return ctx.Err()
}

// extend connects t to a repository that already has a task.
func (r *Run) extend(d, t *workflow.RepoTask, l impact.Link) error {
	finding := workflow.Finding{Source: "Change in " + t.Repo.Name, Blocking: true, Message: l.Goal + "\n" + evidence(l)}
	switch d.State {
	case workflow.Stopped:
		t.Warn("Unresolved: %s needs changes (%s), but its task was stopped.", l.Repo, l.Goal)
		return nil
	case workflow.Ready:
		if !dependsOn(t, d) { // never create a loop of upstreams
			d.Ups = append(d.Ups, t)
		}
		return d.Reopen(finding)
	}
	if !dependsOn(t, d) && !slices.Contains(d.Ups, t) {
		d.Ups = append(d.Ups, t)
	}
	d.Goal += "\n\nAlso required because " + t.Repo.Name + " changed: " + finding.Message
	return nil
}

func dependsOn(t, other *workflow.RepoTask) bool {
	for _, u := range t.Ups {
		if u == other || dependsOn(u, other) {
			return true
		}
	}
	return false
}

func (r *Run) downstreamGoal(t *workflow.RepoTask, l impact.Link) string {
	return fmt.Sprintf(`%s, which this repository uses, is changing: %s

Update this repository so that it works with the new version: %s

Evidence:
%s
For context, the original task in %s was: %s`, t.Repo.Name, t.Summary, l.Goal, evidence(l), r.Tasks[0].Repo.Name, r.opts.Goal)
}

func evidence(l impact.Link) string {
	var b strings.Builder
	for _, e := range l.Evidence {
		fmt.Fprintf(&b, "- %s:%d: %s\n", e.File, e.Line, e.Why)
	}
	return b.String()
}

// ordered lists tasks with upstream repositories first.
func (r *Run) ordered() []*workflow.RepoTask {
	var out []*workflow.RepoTask
	var visit func(t *workflow.RepoTask)
	visit = func(t *workflow.RepoTask) {
		if slices.Contains(out, t) {
			return
		}
		for _, u := range t.Ups {
			visit(u)
		}
		out = append(out, t)
	}
	for _, t := range r.Tasks {
		visit(t)
	}
	return out
}

// publish pushes branches and opens linked draft pull requests, upstream first.
// It keeps going after a failure and records what is missing.
func (r *Run) publish(ctx context.Context) error {
	if r.opts.NoPR {
		return nil
	}
	failed := false
	var created []*workflow.RepoTask
	body := func(t *workflow.RepoTask) (string, error) {
		file := filepath.Join(t.Folder, "logs", "pr-body.md")
		return file, os.WriteFile(file, []byte(r.prBody(t)), 0o600)
	}
	for _, t := range r.ordered() {
		if t.State != workflow.Ready || !t.HasChanges() {
			continue
		}
		file, err := body(t)
		if err == nil {
			err = gitops.Push(ctx, t.WorkDir(), t.Branch)
		}
		if err == nil {
			t.PR, err = gitops.CreateDraftPR(ctx, t.WorkDir(), t.Repo.Name, t.Repo.DefaultBranch, t.Branch, t.Title, file)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			t.PRError = err.Error()
			failed = true
			continue
		}
		created = append(created, t)
		r.opts.Human.Progress(t.Repo.Name, workflow.Ready, "draft PR: "+t.PR)
	}
	if len(r.Tasks) > 1 {
		for _, t := range created { // the bodies can link each other only now
			file, err := body(t)
			if err == nil {
				err = gitops.EditPR(ctx, t.WorkDir(), t.PR, file)
			}
			if err != nil {
				t.Warn("The pull request could not be updated with links: %v", err)
			}
		}
	}
	if failed {
		return ErrPublish
	}
	return nil
}

// cleanup deletes worktrees and clones after success, keeping logs. Problems are
// ignored because the run itself is complete.
func (r *Run) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for name, repo := range r.engine.Finder.Locals(ctx) {
		r.cleanRepo(ctx, name, repo)
	}
	root := r.Tasks[0]
	r.cleanRepo(ctx, root.Repo.Name, root.Repo)
}

func (r *Run) cleanRepo(ctx context.Context, name string, repo *gitops.Repo) {
	folder := r.folder(name)
	entries, err := os.ReadDir(folder)
	if err != nil {
		return // never used in this run
	}
	t := r.find(name)
	keepClone := t != nil && t.HasChanges() && t.PR == "" // the only copy of the branch
	for _, e := range entries {
		path := filepath.Join(folder, e.Name())
		switch {
		case e.Name() == "logs" || e.Name() == "clone":
			continue
		case strings.HasSuffix(e.Name(), "-tools"):
			_ = os.RemoveAll(path)
		default:
			if repo.RemoveWorktree(ctx, path) != nil {
				_ = os.RemoveAll(path)
			}
		}
	}
	_, _ = gitops.Git(ctx, repo.Dir, "worktree", "prune")
	if !keepClone {
		_ = os.RemoveAll(filepath.Join(folder, "clone"))
	}
}
