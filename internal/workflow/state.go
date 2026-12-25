// Package workflow moves one repository through the stages of Otto's workflow.
package workflow

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jiaxinnns/otto/internal/gitops"
	"github.com/jiaxinnns/otto/internal/impact"
	"github.com/jiaxinnns/otto/internal/risk"
	"github.com/jiaxinnns/otto/internal/verify"
)

// State is a position in the workflow.
type State string

// The workflow states. Ready, Waiting and Stopped hand control back to the
// run coordinator.
const (
	Assess    State = "Assess"
	Plan      State = "Plan"
	Approve   State = "Approve"
	Implement State = "Implement"
	Impact    State = "Impact"
	Verify    State = "Verify"
	Waiting   State = "Waiting"
	Review    State = "Review"
	Repair    State = "Repair"
	Escalate  State = "Escalate"
	Ready     State = "Ready"
	Stopped   State = "Stopped"
)

// transitions is the complete list of legal moves.
var transitions = map[State][]State{
	Assess:    {Plan, Escalate},
	Plan:      {Approve, Implement, Escalate},
	Approve:   {Plan, Implement, Verify, Stopped},
	Implement: {Impact, Repair, Escalate},
	Impact:    {Approve, Verify},
	Verify:    {Verify, Repair, Review, Waiting, Escalate},
	Waiting:   {Verify, Escalate},
	Review:    {Repair, Verify, Ready, Escalate},
	Repair:    {Impact, Repair, Escalate},
	Escalate:  {Assess, Plan, Implement, Verify, Review, Repair, Stopped},
	Ready:     {Repair, Verify},
	Stopped:   {},
}

func allowed(from, to State) bool { return slices.Contains(transitions[from], to) }

// Move changes a task's state from outside a stage, using the same table.
func (t *RepoTask) Move(to State) error {
	if !allowed(t.State, to) {
		return fmt.Errorf("%s: illegal transition %s -> %s", t.Repo.Name, t.State, to)
	}
	t.State = to
	return nil
}

// MaxRepairs is the number of repairs allowed without asking a human.
const MaxRepairs = 3

// Finding is a problem to repair or report.
type Finding struct {
	Source   string `json:"-"` // which stage or check produced it
	Blocking bool   `json:"blocking"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Message  string `json:"message"`
}

func (f Finding) String() string {
	where := f.File
	if f.File != "" && f.Line > 0 {
		where = fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	if where != "" {
		where += ": "
	}
	return where + f.Message
}

// PlanDoc is the agent's plan.
type PlanDoc struct {
	Summary       string   `json:"summary"`
	Steps         []string `json:"steps"`
	ExpectedPaths []string `json:"expected_paths"`
	TestIdeas     []string `json:"test_ideas"`
	Interface     bool     `json:"public_interface_change"`
	Dependency    bool     `json:"new_dependency"`
}

// Assessment is the agent's scoring of the task.
type Assessment struct {
	Scope       string   `json:"scope"`
	Complexity  string   `json:"complexity"`
	Consequence string   `json:"consequence"`
	Uncertainty string   `json:"uncertainty"`
	Reasons     []string `json:"reasons"`
	Questions   []string `json:"questions"`
}

// Change is one consumer-visible change.
type Change struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Breaking    bool   `json:"breaking"`
	Description string `json:"description"`
}

// Escalation describes why a human is needed.
type Escalation struct {
	Reason    string
	Resume    State // where one more attempt continues
	CanAccept bool
}

// RepoTask is the workflow for one repository. All of it lives in memory.
type RepoTask struct {
	Repo   *gitops.Repo
	Root   bool
	Folder string // this repository's folder inside the run
	Branch string
	State  State

	Goal    string // user task, or why this repository must change
	Ups     []*RepoTask
	HeadSHA string // latest commit made by Otto

	Assessment  Assessment
	Tier        risk.Tier
	RiskReasons []string
	Plan        PlanDoc
	Approved    bool
	replan      string // the human's requested changes
	redo        bool   // the plan changed after code existed

	Title    string
	Summary  string
	Response string // the implementer's latest explanation
	session  string

	Changes      []Change
	Interface    bool
	Links        []impact.Link
	Searched     []string // where impact analysis looked
	impactSHA    string
	impactFailed bool

	checks     []verify.Check
	checksKey  string
	Results    map[string]verify.Result
	measured   map[string]time.Duration
	budgetUps  int
	verified   string // commit whose verification finished
	TestedWith map[string]string
	provenUps  map[string]string // upstream commits a passing test really used

	reviewed  string // commit whose review finished
	Findings  []Finding
	feedback  []Finding // input for the next repair
	Repairs   int
	limit     int // raised by one each time a human allows another attempt
	signature string
	repeats   int

	Accepted   string // commit whose failures a human accepted
	escalation Escalation
	WaitingOn  string // upstream repository that must change
	UpFinding  Finding

	Warnings []string
	PR       string
	PRError  string
}

// NewTask creates the task for a prepared repository.
func NewTask(repo *gitops.Repo, folder, branch, goal string, root bool) *RepoTask {
	return &RepoTask{
		Repo: repo, Folder: folder, Branch: branch, Goal: goal, Root: root,
		State: Assess, HeadSHA: repo.BaseSHA, limit: MaxRepairs,
		Results: map[string]verify.Result{}, measured: map[string]time.Duration{}, TestedWith: map[string]string{},
	}
}

// HasChanges reports whether Otto committed anything.
func (t *RepoTask) HasChanges() bool { return t.HeadSHA != t.Repo.BaseSHA }

// Warn records something for the report, once.
func (t *RepoTask) Warn(format string, args ...any) {
	if w := fmt.Sprintf(format, args...); !slices.Contains(t.Warnings, w) {
		t.Warnings = append(t.Warnings, w)
	}
}

// Reopen sends a Ready task back to Repair because of a finding elsewhere.
func (t *RepoTask) Reopen(f Finding) error {
	t.feedback, t.Accepted = []Finding{f}, ""
	return t.Move(Repair)
}

// Stale reports whether an upstream changed after this task was tested.
func (t *RepoTask) Stale() bool {
	for _, u := range t.Ups {
		if t.TestedWith[u.Repo.Name] != u.HeadSHA {
			return true
		}
	}
	return false
}

// Retest sends a Ready task back to Verify after an upstream change. Failures a
// human accepted earlier have to be accepted again.
func (t *RepoTask) Retest() error {
	t.Accepted = ""
	return t.Move(Verify)
}

// EscalateWaiting hands a blocked task to the human.
func (t *RepoTask) EscalateWaiting(reason string) error {
	t.feedback = []Finding{t.UpFinding}
	t.escalation = Escalation{Reason: reason, Resume: Repair, CanAccept: true}
	return t.Move(Escalate)
}

// Unresolved returns failures and blocking findings a human accepted.
func (t *RepoTask) Unresolved() []string {
	var out []string
	for _, r := range t.Results {
		if r.Status == verify.Failed {
			out = append(out, fmt.Sprintf("Check failed: %s (%s)", r.Check.Command(), r.Check.Repo))
		}
	}
	slices.Sort(out)
	for _, f := range t.Findings {
		if f.Blocking {
			out = append(out, "Review finding: "+f.String())
		}
	}
	return out
}

// readyGate is the main safety check. Every condition applies to the current commit.
func readyGate(t *RepoTask) error {
	accepted := t.Accepted == t.HeadSHA
	switch {
	case t.verified != t.HeadSHA:
		return errors.New("gate: the current commit has not been verified")
	case t.HasChanges() && t.reviewed != t.HeadSHA:
		return errors.New("gate: the current commit has not been reviewed")
	case t.Tier == risk.High && !t.Approved:
		return errors.New("gate: a high-risk change was not approved")
	case t.Stale():
		return errors.New("gate: an upstream repository changed after testing")
	case !accepted && len(t.Unresolved()) > 0:
		return fmt.Errorf("gate: unresolved problems: %v", t.Unresolved())
	}
	for _, c := range t.checks {
		if !c.Mandatory(t.Repo.Name) {
			continue
		}
		if r, ok := t.Results[c.Key()]; !accepted && (!ok || r.Commit != t.HeadSHA) {
			return fmt.Errorf("gate: mandatory check %q did not run on the current commit", c.Command())
		}
	}
	return nil
}
