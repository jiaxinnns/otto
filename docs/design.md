# Otto: Technical Design

| | |
| --- | --- |
| Status | MVP implemented, except the evaluation in section 6 |
| Scope | MVP |
| Audience | Developers with no prior context on Otto. Slight Go familiarity is enough. |

## 1. Problem and Goals

Otto is a command-line tool that takes a development task, drives an existing coding agent (Claude Code, Codex or Cursor) through a fixed engineering workflow, and produces tested, reviewed draft pull requests (PRs).

### 1.1 Problem

Coding agents can write features and fix bugs, but finishing a task reliably still needs a developer watching.

| Problem | What goes wrong today |
| --- | --- |
| Cross-repository dependencies | An agent changes one repository and misses what breaks in another. Loading every repository as context is expensive. |
| Verification | Running every test is slow. Running too few misses regressions. |
| Unreliable workflows | Prompts and skills ask an agent to follow steps, but cannot guarantee that it does. |
| Supervision cost | Developers approve plans, chase failures and answer questions, even for small changes. |
| Documentation drift | Code changes leave docs wrong, which then misleads people and agents. |

Two 2026 studies support the last point:

- Of 29,669 AI-generated PRs, 63.2% changed code without touching any documentation file [1]. The authors call this a proxy: some of those changes needed no doc update, and there is no human baseline.
- When documentation contradicted the code in controlled experiments, 32.7-41.6% of *successfully resolved* agent runs still showed changed behaviour. Agents explicitly noticed the conflict in at most 7.54% of affected runs [2].

The second result shapes the design: a passing task does not show that the docs are right, and an agent cannot be relied on to notice by itself. Otto therefore checks documentation as an explicit step.

### 1.2 Goals

1. Complete small, low-risk tasks with no human input before the draft PR.
2. Require approval for consequential changes, enforced by code rather than by a prompt.
3. Find affected repositories, then update and test them as part of the same run.
4. Choose tests by risk, relevance and cost.
5. Report honestly. Anything failed, skipped or unproven is shown as such.

### 1.3 Non-goals for the MVP

- Merging PRs. A human always reviews and merges.
- Databases, saved sessions, or resuming an interrupted run.
- Slack or Telegram approvals, user-defined workflows, distributed workers.
- Running several repositories in parallel.
- Replacing the coding agent. Otto calls existing CLIs and uses their existing logins.

### 1.4 Terms

| Term | Meaning |
| --- | --- |
| Run | One execution of Otto for one user task. |
| Repo task | The full workflow applied to one repository. A run has one or more. |
| Root repository | The repository where the user started Otto. |
| Upstream / downstream | Downstream code depends on upstream code. |
| Candidate | The proposed, unreleased version of a repository that Otto is testing. |
| Check | Any verification command: lint, type check, build or test. |
| Worktree | A Git feature: a second working folder for the same repository, on its own branch. |

---

## 2. Solution Overview

### 2.1 Core idea

**Go code decides what happens next. Agents do the work that needs judgement.**

| Go code (deterministic) | Agent (judgement) |
| --- | --- |
| Stage order and retry limits | Assessing and planning the task |
| Approval gates and final risk tier | Writing code and docs |
| Running checks and recording results | Finding semantic impact across repositories |
| Git commits, pushes and PRs | Diagnosing failures |
| Validating agent output | Reviewing code and docs |

An agent cannot skip a step, because it never chooses the next step. It returns structured data, and Go code acts on it.

### 2.2 Components

```mermaid
flowchart TD
    User[Developer terminal] --> CLI[CLI and prompts]
    CLI --> Coordinator[Run coordinator]
    Coordinator --> Engine[Workflow engine]
    Engine --> Risk[Risk policy]
    Engine --> Agent[Agent adapters]
    Engine --> Impact[Impact analysis]
    Engine --> Verify[Verification]
    Verify --> Candidate[Candidate substitution]
    Coordinator --> Publish[PR publisher]
    Agent --> AgentCLI[Claude Code, Codex or Cursor CLI]
    Impact --> GH[gh CLI]
    Publish --> GH
    Engine --> Git[Git CLI]
```

- The **workflow engine** moves *one* repository through the stages.
- The **run coordinator** manages *all* repositories in the run: it starts new repo tasks, reopens old ones and publishes PRs at the end.

### 2.3 Example

This example is used throughout the document. Three repositories depend on each other:

`acme/config-lib` (Python library) <- `acme/deploy-cli` (Python CLI) <- `acme/ci-scripts` (calls the CLI)

The developer runs `otto run "Reject unknown keys in load_config"` inside `config-lib`.

1. Otto assesses the task as medium risk, prints a plan and continues.
2. The agent changes `load_config` and its docs. Otto commits the result to a new branch.
3. Impact analysis finds that `deploy-cli` passes an unknown key, so it needs an edit.
4. Otto finishes checks and review for `config-lib`.
5. Otto starts the same workflow for `deploy-cli`, testing it against the new `config-lib`.
6. That work renames a CLI flag used by `ci-scripts`, so the workflow runs there too.
7. Otto opens three linked draft PRs with a suggested merge order.

### 2.4 Code layout

```text
cmd/otto/            program entry point
internal/cli/        commands, terminal prompts, progress output
internal/run/        run coordinator, limits, final report
internal/workflow/   state machine and stages
internal/risk/       risk tiers and rules
internal/agent/      Claude Code, Codex and Cursor adapters, JSON schemas, prompts
internal/impact/     repository discovery and evidence
internal/manifest/   package names, commands and dependencies from project files
internal/verify/     check discovery, selection, execution
internal/candidate/  testing downstream code against a candidate
internal/gitops/     Git and gh commands
internal/proc/       starting, timing out and killing subprocesses
```

Go treats packages under `internal/` as private, so other projects cannot import them.

---

## 3. Harness Workflow

### 3.1 State machine

Each repo task follows this state machine.

```mermaid
stateDiagram-v2
    [*] --> Assess
    Assess --> Plan
    Plan --> Approve: high risk
    Plan --> Implement: low or medium risk
    Approve --> Plan: changes requested
    Approve --> Implement: approved
    Approve --> Verify: approved after code exists
    Approve --> Stopped: rejected
    Implement --> Impact
    Implement --> Repair: commit hook rejected it
    Impact --> Approve: risk or scope grew
    Impact --> Verify
    Verify --> Repair: check failed
    Verify --> Review: checks finished
    Verify --> Waiting: upstream must change
    Waiting --> Verify: upstream updated
    Waiting --> Escalate: upstream cannot be fixed
    Review --> Repair: blocking findings
    Review --> Verify: more testing needed
    Review --> Ready: gate passed
    Repair --> Impact
    Repair --> Escalate: limit reached
    Escalate --> Repair: one more attempt
    Escalate --> Review: human accepts failures
    Escalate --> Stopped: human stops
    Ready --> Repair: reopened by another repository
    Ready --> Verify: tested version is out of date
    Ready --> [*]
    Stopped --> [*]
```

To keep the diagram readable, one path is left out: if an agent call fails twice, any agent stage except Impact moves to `Escalate`, and "one more attempt" returns to that stage. Impact is non-blocking (section 5.2).

PRs are created at run level, after every repo task is `Ready` or `Stopped` (section 3.7).

### 3.2 How the engine enforces it

Each stage is a Go function that does its work and returns the next state. The engine checks that move against a fixed table.

```go
// A StageFunc runs one stage and returns the state to move to.
// ctx carries cancellation, so Ctrl-C stops all work underneath it.
type StageFunc func(ctx context.Context, t *RepoTask) (State, error)

func (e *Engine) Drive(ctx context.Context, t *RepoTask) error {
    // Ready, Waiting and Stopped hand control back to the coordinator.
    for t.State != Ready && t.State != Waiting && t.State != Stopped {
        next, err := e.stages[t.State](ctx, t)
        if err != nil {
            return err
        }
        if !allowed(t.State, next) {
            return fmt.Errorf("illegal transition %s -> %s", t.State, next)
        }
        if next == Ready {
            if err := readyGate(t); err != nil {
                return err
            }
        }
        t.State = next
    }
    return nil
}
```

`readyGate` is the main safety check. A repo task becomes `Ready` only if, **for the current commit**:

- all mandatory checks ran and none has an unresolved failure;
- an independent review ran and left no blocking finding;
- any approval the risk tier requires was given.

A human can accept failures at `Escalate`. This is offered only once code exists and its checks have run. Review still runs if that commit has not been reviewed, so accepting a failure never skips it. The gate records the decision, and the failures appear at the top of the PR.

### 3.3 State kept in memory

```go
type RepoTask struct {
    Repo       string            // "owner/name"
    State      State
    Goal       string            // user task, or why this repository must change
    Tier       Tier              // Low, Medium or High
    Plan       Plan
    Approval   *Approval         // nil until a human approves
    BaseSHA    string            // commit the branch started from
    HeadSHA    string            // latest commit made by Otto
    TestedWith map[string]string // upstream repo -> candidate commit tested
    Links      []Link            // downstream repositories found
    Results    []CheckResult
    Findings   []Finding
    Repairs    int
    Warnings   []string
}
```

A run holds a map from repository name to `*RepoTask`. This is the only state. If Otto exits, the run is over.

Otto also writes output files for people to read: agent output, check logs and `report.md`. **It never reads files from an earlier run.**

### 3.4 Stages

| Stage | Who | Input | Output | If it fails |
| --- | --- | --- | --- | --- |
| Assess | Agent (read-only), then Go | Goal, repository | Scores, reasons, questions | Escalate |
| Plan | Agent (read-only) | Goal, assessment | Steps, expected paths, test ideas | Escalate |
| Approve | Human | Plan, risk reasons | Approve, request changes or reject | Stop if there is no terminal |
| Implement | Agent (can edit), then Go commits | Goal, plan, upstream diff | Commit | Escalate |
| Impact | Agent (read-only) and Go | Diff | Downstream links with evidence | Warn and test more |
| Verify | Go | Diff, links | Check results | Repair |
| Review | Second agent (read-only) | Diff, plan, results, related docs | Findings | Repair |
| Repair | Agent (can edit), then Go commits | Failures and findings | Commit | Escalate at the limit |

Notes:

- **Questions.** Assess can return questions that would change the implementation. Otto asks them together, once, before planning.
- **Independent review.** The reviewer always starts a new session and sees the diff and results, not the implementer's conversation.
- **Avoiding repeat work.** Review is skipped if that exact commit was already reviewed. Impact reuses its last result if a repair touched only tests and docs.

### 3.5 Risk policy

The agent scores four dimensions as low, medium or high, with reasons. **Go code decides the tier.**

1. Start with the highest of scope, complexity and consequence.
2. Apply the rules below. A rule can raise the tier but never lower it.
3. High uncertainty does not raise the tier. It triggers questions.

| Rule | Minimum tier |
| --- | --- |
| Authentication, permissions, cryptography or secrets paths | High |
| Database migrations | High |
| CI, deployment or infrastructure config | High |
| More than 30 files or 1,500 changed lines | High |
| More than 10 files or 400 changed lines | Medium |
| Public interface changed or removed | Medium |
| New third-party dependency | Medium |

Line counts ignore lockfiles and generated files. All thresholds are starting values to tune during evaluation.

| Tier | Plan | Approval | Test time budget |
| --- | --- | --- | --- |
| Low | A few lines | None | 5 min |
| Medium | Short plan, printed | None | 15 min |
| High | Full plan | Required | 45 min |

The rules run twice: on the plan's expected paths, then on the **actual diff** during Impact. The second run can raise the planned tier but not lower it. Otto asks for approval at that point if:

- the tier has become High and nobody has approved it; or
- a plan was approved, but more than 5 changed files fall outside its expected paths.

### 3.6 Recursion across repositories

When Impact decides that a downstream repository needs an edit, Otto **does not ask for permission to include it**. It creates a repo task that goes through the whole workflow, including its own impact analysis, which may find further repositories.

```mermaid
sequenceDiagram
    participant C as Coordinator
    participant A as config-lib
    participant B as deploy-cli
    participant D as ci-scripts
    C->>A: run full workflow
    A-->>C: Ready, deploy-cli needs an edit
    C->>B: run full workflow with config-lib candidate
    B-->>C: Ready, ci-scripts needs an edit
    C->>D: run full workflow with deploy-cli candidate
    D-->>C: Ready, no more links
    C->>C: publish three linked draft PRs
```

The new repository keeps its own risk gate. Adding `deploy-cli` never needs approval, but if the change *inside* it is high risk, such as a database migration, Otto still asks.

The coordinator is a simple loop over a queue, not nested function calls:

```go
for t := run.nextUnfinished(); t != nil; t = run.nextUnfinished() {
    if err := engine.Drive(ctx, t); err != nil {
        return err
    }
    run.addDownstream(t) // queue new repositories, or reopen known ones
    run.reopenStale(t)   // retest anything that used an older commit of t
}
return publish(ctx, run)
```

**Loops between repositories.** Each repository has at most one repo task. If work in `deploy-cli` shows that `config-lib` is wrong, `deploy-cli` moves to `Waiting` and Otto reopens the `config-lib` task at `Repair` with that finding, instead of creating a second one. Once `config-lib` is `Ready` again, `deploy-cli` continues from `Verify`. If the upstream task stops, or two tasks end up waiting for each other, Otto escalates.

**Out-of-date results.** `TestedWith` records which upstream commit each repository was tested against. If `config-lib` changes later, `deploy-cli` returns to `Verify`, and any failures a human accepted there must be accepted again.

**Why it always ends:**

| Limit | Default | When reached |
| --- | --- | --- |
| Repositories edited per run | 5, including the root | Report the rest as unresolved |
| Repairs per repository, including reopenings | 3 | Escalate |
| Same check failing with the same error after a repair | 2 in a row | Escalate early |
| One agent call | 30 min | Kill, retry once, then escalate |
| One check | 10 min, or the remaining budget if longer | Kill and mark failed |

Retesting happens only after a new commit, and the number of commits is limited by the repair limit. Only a human can grant extra attempts, one at a time.

### 3.7 Creating PRs

Otto opens PRs once all repo tasks have finished, so a late finding can still fix an earlier repository before anyone sees a PR.

1. Push each `Ready` branch, upstream repositories first.
2. Create each PR with `gh pr create --draft --base ... --head ... --title ... --body-file ...`.
3. Update the PR bodies with `gh pr edit --body-file` to link them and state the merge order.

Each PR body contains a summary, risk tier and reasons, a table of checks and exact commits tested, doc changes, related PRs, and unresolved warnings.

- `--no-pr` skips this step and leaves the result as local branches. Repositories without a remote always work this way.
- If one repository is `Stopped`, the others are still published with a warning. If the root is stopped, nothing is published.
- If a push or PR creation fails partway, Otto keeps the PRs already created and lists what is missing.
- A downstream PR may fail its own CI until the upstream change is released. Otto states this in the PR and never pins a version that does not exist yet.

### 3.8 Human interaction

`otto` with no arguments opens a simple interactive prompt. `otto run "..."` starts directly. Both use the same line-based prompts, built on Go's standard library plus a small terminal-detection package. A full-screen interface is not worth its cost for the MVP.

```text
$ otto
Task> Move session tokens to the new auth service
[session-api] Assess     high risk: authentication code
[session-api] Plan       4 steps, 7 files
  1. Add a client for the auth service ...
Approve? [a]pprove  [c]hange  [r]eject > c
What should change? > Keep the old token format readable for one release
```

After a run, the interactive mode offers to take another task. Each task is a separate run with nothing carried over.

Otto interrupts the user only for blocking questions, High-tier approval, growth beyond an approved plan, and escalation. Everything else becomes a warning in the report.

If there is no terminal (for example, in CI) and a human is needed, Otto stops. **It never assumes approval.**

| Exit code | Meaning |
| --- | --- |
| 0 | Draft PRs created, no unresolved failures |
| 1 | Otto or a required tool failed |
| 2 | Invalid command or config |
| 3 | Stopped by the user |
| 4 | Human input needed, but no terminal available |
| 5 | Draft PRs created with failures the user accepted |

---

## 4. Technology and Integrations

| Component | Choice | Reason |
| --- | --- | --- |
| Language | Go | Good subprocess control, single native executable per platform |
| CLI | Cobra | Established command framework |
| Workflow | Custom state machine | Small, explicit and easy to test |
| State | In memory, plus output files | No sessions to manage |
| Agents | Claude Code, Codex, Cursor | Reuse existing tools and logins |
| Git | Git CLI and worktrees | Isolated changes per repository |
| GitHub | `gh` CLI | Reuses existing login |

### 4.1 Agent adapters

The rest of Otto does not know which agent it is using. All of them sit behind a Go *interface*, which is a list of methods a type must provide:

```go
type Agent interface {
    Run(ctx context.Context, req Request) (Result, error)
}

type Request struct {
    Dir       string // worktree to run in
    Prompt    string // sent through stdin
    Schema    []byte // JSON Schema the final answer must match
    CanEdit   bool   // false for assess, plan, impact and review
    SessionID string // set only when continuing for a repair
}

type Result struct {
    Output    json.RawMessage // validated by Go before use
    SessionID string
    Usage     Usage           // tokens, and cost where available
}
```

| | Claude Code | Codex | Cursor |
| --- | --- | --- | --- |
| Command | `claude -p --output-format json` | `codex exec --json -` | `agent -p --output-format json --trust` |
| Structured answer | `--json-schema <schema>`, read `structured_output` | `--output-schema <file> -o <file>` | Schema in the prompt, JSON found in `result` |
| Read-only | `--tools "Read,Grep,Glob" --permission-mode dontAsk --strict-mcp-config` | `--sandbox read-only` | `--mode ask` |
| Can edit | `--permission-mode acceptEdits` plus allowed tools | `--sandbox workspace-write` | `--force` plus deny rules |
| Continue a session | `--resume <id>` | `codex exec resume <id>` | `--resume <id>` |

Details that matter:

- **Validation.** A missing, malformed or error result is a failure, never a pass. Claude Code can report `subtype: "success"` alongside `is_error: true`, so the adapter checks `is_error`.
- **Rejected logins.** A 401 or 403 stops the run at once with a login hint, because a retry cannot help. `claude auth status` can report a login as valid when the API rejects it, so Otto relies on the first real call.
- **Do not use Claude's `--bare` flag.** It ignores existing OAuth logins and skips `CLAUDE.md`, which holds project instructions. The trade-off is that the project's own hooks are loaded, and its MCP servers too in steps that can edit (section 8.1).
- **Cursor has no schema option.** Its reply can also have progress text joined directly to the JSON. The adapter takes the last JSON object that matches the schema. If there is none, it asks once, in the same session, for the answer in the right format.
- **Cursor settings.** Each run uses a private copy of the user's CLI settings with extra deny rules for `git push`, `git commit` and `gh`. The user's own file is not changed. Cursor stores sessions in the same folder, so one folder serves the whole run and is deleted at the end.
- **Cost.** Cursor and Codex report tokens only. On resumed Claude sessions the reported cost covers the whole conversation. The adapter subtracts the previous total.
- **Changing CLIs.** These flags change between versions. Each adapter's reply parser is a separate function with its own tests, so a format change is easy to find and fix. Otto does not check CLI versions.

### 4.2 Git and files

All files for a run live in the operating system's user cache folder:

```text
otto/runs/<run-id>/
  report.md
  repos/<owner>-<name>/
    clone/       only if there was no local copy
    work/        worktree where the agent edits
    verify/      disposable worktree for checks
    base/        original commit, for comparing failures
    scan/        copy that impact analysis reads
    snap-<sha>/  copy that candidate packages are built from
    *-tools/     virtual environments, tarballs and command wrappers
    logs/
```

- Work happens on branch `otto/<run-id>`, starting from the latest remote default branch. The user's own checkout is not modified. If it has uncommitted changes, Otto warns that they are not included.
- **Only Go code commits and pushes.** After each agent call, Go checks the branch and commit. If the agent made its own commits, Otto folds them back into uncommitted changes and commits them itself.
- After a read-only call, any changed file is discarded and the call counts as failed.
- The repository's commit hooks run normally. A hook failure is treated like a failed check.
- After a successful run, Otto deletes the clones and worktrees and keeps the report and logs. After a failure it keeps everything and prints the path.

### 4.3 Configuration

One optional file, `otto/config.yaml`, in the user's config folder:

```yaml
agents:
  implementation: codex
  review: claude     # each can be claude, codex or cursor
```

The implementation agent also handles assessment, planning and impact analysis. Without a config file, Otto uses the values above. `--agent <name>` uses one agent for both roles in a single run. If a configured agent is not installed, an installed one takes over its role. When one agent has both roles it uses separate sessions, and the report says so.

### 4.4 Cross-platform notes

- Commands run as a program plus a list of arguments, not as shell strings. This avoids quoting bugs and shell injection.
- Go's default cancellation kills only the direct child process, and test runners often start more. `internal/proc` uses process groups on macOS and Linux and job objects on Windows to stop the whole tree.

---

## 5. Cross-Repository Impact and Verification

### 5.1 Finding affected repositories

Impact analysis answers three questions: what changed for consumers, who uses it, and does it matter to them?

1. **Describe the change.** The agent lists changed interfaces: functions, CLI flags, file formats, package names.
2. **Find candidates (Go).** Otto searches for those names in:
   - manifests such as `pyproject.toml` and `package.json`, docs and CI files;
   - local clones next to the current repository;
   - GitHub, using `gh search code --owner <same owner>`.
3. **Investigate.** The agent reads the matching code in each candidate and returns a link.

```go
type Link struct {
    Repo       string
    Evidence   []Evidence // file, line and why it matters
    Confidence string     // confirmed, likely or possible
    Action     string     // none, test or edit
}
```

Go checks that every evidence file and line exists. A link without valid evidence becomes a warning and triggers no work.

GitHub code search is best effort. It uses an older search engine and can miss matches, so the report says which sources were searched and never claims the list is complete.

### 5.2 Acting on a link

| Situation | Action |
| --- | --- |
| `none` | Record it in the report. |
| `test` | Run relevant downstream tests during this repository's Verify stage. |
| `edit`, with write access | Start or reopen a repo task (section 3.6). |
| `edit`, without write access | Report as unresolved. |
| Repository cannot be cloned | Report as unresolved. |
| Impact analysis itself failed | Warn, and use the next higher test budget. |

If a downstream `test` fails, the agent diagnoses which side should change. If the current repository is wrong, it goes to `Repair`. If the downstream code must adapt, the link becomes `edit` and the failure moves to that repo task. If an upstream repository in this run is wrong, the current task moves to `Waiting` (section 3.6).

Write access is read with `gh repo view --json viewerPermission`. Unresolved impacts never block the run.

### 5.3 Finding checks

Otto reads existing instructions in this order: `AGENTS.md` and `CLAUDE.md`, contributor docs, package scripts and Makefiles, CI workflows, then standard commands for the language. An optional `test.md` is read if present but never required.

The agent proposes checks from these files. Before running one, Go confirms that:

- the named source file contains that command, script or target;
- any test files passed as arguments exist;
- it is not a publish, deploy or push command, or an inline shell script.

Otto installs dependencies itself before running checks. npm scripts and Make targets are supported only in the repository's root folder.

Checks that need missing secrets or services are marked `Skipped`, with the reason.

### 5.4 Choosing checks

**Mandatory checks always run first:** format, lint, type check, build, and unit tests that directly cover changed files. They do not count against the time budget.

The remaining checks are ranked, then run in order until the tier's budget is used:

```text
score = relevance x risk / estimated minutes
```

| Factor | Values |
| --- | --- |
| Relevance | 3 = covers the changed code, 2 = covers a direct consumer, 1 = same area |
| Risk | 1-3, the consequence if the covered component breaks |
| Estimated minutes | 1 = unit, 5 = integration, 15 = end-to-end |

Minutes are rough defaults by test type. Once a check has run, Otto uses its measured time **for the rest of that run only**. No timings are saved.

Example for `config-lib` (Medium tier, 15 minutes):

| Check | Relevance | Risk | Minutes | Score | Result |
| --- | --- | --- | --- | --- | --- |
| Other unit tests | 1 | 2 | 1 | 2.0 | Run |
| `deploy-cli` config tests | 2 | 3 | 5 | 1.2 | Run |
| `config-lib` integration tests | 3 | 2 | 5 | 1.2 | Run |
| `deploy-cli` end-to-end tests | 2 | 3 | 15 | 0.4 | Skipped, listed in the report |

The budget moves up one tier when a check fails, the reviewer identifies a new risk, or impact is uncertain. High is the maximum. Skipped checks are always listed.

This is simpler than Stripe's Selective Test Execution, which records the files each test opens and reruns the tests affected by a change [3]. That is more precise, but needs instrumentation and stored data that Otto does not have.

### 5.5 Interpreting failures

| Step | Outcome |
| --- | --- |
| 1. Rerun the failed check once | Passes: `Flaky`, reported and not blocking |
| 2. Run it on the original commit, with the original upstream versions | The same tests fail: `PreExisting`, reported and not blocking |
| 3. Otherwise | `Failed`, sent to `Repair` |

If the output names individual tests, Otto compares the names, so a new failure in an already failing suite still counts as `Failed`. If it does not, as with most linters, new problems cannot be told apart and the report says so. A check whose test files are new is never `PreExisting`.

The full set of results is `Passed`, `Failed`, `Flaky`, `PreExisting`, `Skipped` and `Unverified`. Only `Passed` counts as success in the report.

After a repair, Otto reruns the failed checks, all mandatory checks, and any check covering files the repair touched.

### 5.6 Testing against the candidate version

Downstream tests normally use the *released* version of a dependency, so they would pass without testing the change. Otto swaps in the candidate, then proves it was used.

| Dependency | How it is swapped in | Proof |
| --- | --- | --- |
| CLI executable | Build it and put a small wrapper first on `PATH` | The wrapper logged at least one call during the test |
| Python package | Install it into a new virtual environment together with the downstream package. If a version pin forbids that, force it in with `--force-reinstall --no-deps` and report what `pip check` says | Package metadata in that environment points to the candidate folder |
| JavaScript package | `npm pack`, then `npm install --no-save <tarball>` | npm's install record shows every copy resolving to the tarball |

- Swapping happens only in the disposable `verify/` worktree, so overrides cannot end up in a PR.
- If the proof fails, the result is `Unverified`, even if the tests passed.
- In a repository's own task, checks such as lint never touch the candidate. There, Otto reports compatibility separately for each upstream: `Passed` only if at least one passing test provably used it.
- Candidates can depend on other candidates. When testing `ci-scripts`, the new `deploy-cli` is built with the new `config-lib`.
- The report records the exact commit of both repositories.
- Any other dependency type is reported as `Unverified`. For JavaScript, the MVP supports npm. pnpm and Yarn come later.

### 5.7 Documentation check

This is part of Review and covers only what changed.

1. Go searches docs for changed names, flags and paths. Searching the whole repository finds duplicate copies of the same fact, which often go stale separately.
2. The reviewer compares each match with the **code**, treating the docs as claims to verify.
3. Clear errors go to `Repair`. Anything uncertain is reported as a warning.

Planning and implementation prompts carry the same instruction: confirm documented behaviour against code or tests before relying on it.

---

## 6. Evaluation

Otto will be evaluated on real, connected repositories with no project-specific code. Each task runs several times per setup, because agent results vary. Compared setups use the same models and starting commits.

| Experiment | Compare | Measure |
| --- | --- | --- |
| A. Cross-repository impact | Otto with and without the Impact stage, and the agent alone | Affected repositories found and missed, false alarms, downstream correctness, tokens, time, human input |
| B. Test selection | All tests, simple path-based rules, Otto's selection | Test time, regressions caught, defects missed |
| C. Documentation | Same tasks with and without extra repository docs | Dependencies found, test choices, success, tokens |
| D. Autonomy | Otto and the agent alone | Interventions per task, wrong approval decisions, successful repairs, verified completion, cost |

- **Ground truth.** For A and B, insert known breaking changes. After every run, execute the full test suites separately, so Otto is not graded on its own checks.
- **Wrong approval decisions.** Count both kinds: consequential changes that went ahead without asking, and trivial ones that interrupted. The first is worse.
- **Secondary documentation experiment.** Insert known doc errors, then measure how many Otto finds and fixes. Do not infer this from task success, because successful runs can hide the effect [2].

The main success criterion is that Otto lowers test cost and human input **without** more missed defects than running all tests.

---

## 7. MVP and Build Order

The MVP must complete one workflow across at least two connected repositories. Each milestone is usable by itself.

| Milestone | Contents | Done when |
| --- | --- | --- |
| 1. Skeleton | CLI, state machine, subprocess runner, fake agent | A scripted fake agent passes through every state, and illegal moves are rejected |
| 2. Single repository | One real agent, worktrees, mandatory checks, draft PR | A small task produces a draft PR and leaves the user's checkout unchanged |
| 3. Oversight and repair | Risk policy, prompts, second agent, review, repair limits | A high-risk task cannot proceed without approval, and repeated failure escalates |
| 4. Impact and recursion | Discovery, evidence, repo task queue, linked PRs | A breaking change produces PRs in two repositories, and a dependency cycle ends |
| 5. Smarter verification | Candidate swapping, check ranking, failure comparison, doc check | Tests prove they used the candidate, and a wrong version is reported as `Unverified` |
| 6. Evaluation and release | Experiments A-D, builds for three platforms | Results are published, and the binaries run on Windows, macOS and Linux |

**Testing Otto itself.** The fake agent returns scripted answers, so workflow, limits and recursion are tested without model calls. Git behaviour is tested on temporary local repositories. Only a few tests call real agents.

---

## 8. Risks and Decisions

### 8.1 Security and trust

Otto runs agent-written code and repository scripts with the developer's own permissions.

| Risk | Mitigation | What remains |
| --- | --- | --- |
| Agent pushes or opens PRs itself | `git push` and `gh` are denied to Claude and Cursor, Cursor also gets a Git setting that makes pushing to `origin` fail, Codex has no network by default, and GitHub token variables are removed from agent and check environments | A script could still use credentials stored on the machine |
| Malicious instructions in repository text | Go controls stages, approvals and publishing | An agent could still write bad code, so human review matters |
| Running code from unknown repositories | Search only the same owner, and edit only with write access | Trusted repositories can still contain harmful scripts |
| Project hooks and MCP servers run automatically | Documented: use Otto only on repositories you trust | Same exposure as running the agent directly |

Codex runs its commands in an operating-system sandbox, with network access off by default. Otto therefore installs dependencies itself instead of asking the agent to. The permission rules used for Claude and Cursor are a guardrail, **not** a sandbox, and the checks Otto runs are never sandboxed. Cursor's edit steps can run any other command and use the network. Running Otto in a container is the recommended option for stronger isolation.

### 8.2 Other failure cases

| Case | Behaviour |
| --- | --- |
| Missing tool or login | Checked at startup, before any work |
| Ctrl-C | Stop all child processes, keep files, print their location |
| Otto crashes | The run cannot resume. Branches and worktrees remain for manual recovery |
| Agent rate limit | The agent CLI retries first, then Otto's one retry, then escalation |
| Default branch moves during a run | Continue on the original commit. GitHub shows any conflict on the PR |

### 8.3 Alternatives considered

| Alternative | Why not |
| --- | --- |
| One long prompt or skill | Cannot guarantee that steps run |
| Agent hooks only | Work inside one agent session, but do not coordinate repositories, approvals and PRs |
| Workflow engine such as Temporal | Needs a server and storage, too heavy for a local CLI |
| Saving state or test timings | Better estimates and resumable runs, but adds storage and stale data. Left out by decision |
| Asking before adding each repository | Interrupts often. The repository limit and per-repository risk gate cover the main danger |
| Opening each PR as soon as it is ready | Faster feedback, but later findings could change a PR already under review |

### 8.4 Questions for reviewers

1. Should Medium-tier tasks proceed without approval? This design says yes, to limit interruptions.
2. Is 5 repositories per run a sensible limit?
3. Is it acceptable to recommend a container for isolation, or should the MVP require one?

---

## References

1. W. De Michele, K. Tantithamthavorn. *Documentation Drift in AI-Generated Pull Requests*. [arXiv:2610.27381](https://arxiv.org/abs/2610.27381), 2026.
2. Z. Lyu et al. *Same Code, Different Behavior: A Controlled Mutation Study of Code-Documentation Inconsistency in Coding Agents*. [arXiv:2612.33345](https://arxiv.org/abs/2612.33345), 2026.
3. Stripe. [*Selective Test Execution at Stripe: Fast CI for a 50M-line Ruby monorepo*](https://stripe.dev/blog/selective-test-execution-at-stripe-fast-ci-for-a-50m-line-ruby-monorepo), 2026.
4. Agent CLI documentation: [Claude Code non-interactive mode](https://code.claude.com/docs/en/headless), [Codex non-interactive mode](https://learn.chatgpt.com/docs/non-interactive-mode), [Codex approvals and security](https://learn.chatgpt.com/docs/agent-approvals-security.md), [Cursor CLI](https://cursor.com/docs/cli/overview).
