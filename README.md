# Otto

Otto takes a development task, drives an existing coding agent (Claude Code, Codex or Cursor) through a fixed workflow, and produces tested, reviewed draft pull requests. It follows the change into other repositories that depend on it.

Go code decides every step, so checks, approvals and review cannot be skipped. See [docs/design.md](docs/design.md) for how it works.

## Setup

You need Git, the [GitHub CLI](https://cli.github.com) (`gh auth login`), and one coding agent: Claude Code (`claude auth login`), Codex (`codex login`) or the [Cursor CLI](https://cursor.com/docs/cli/overview) (`agent login`). Then, with Go installed:

```sh
make build      # creates ./otto
make dist       # builds for macOS, Linux and Windows
```

## Use

Run Otto inside the repository you want to change:

```sh
otto                                # interactive
otto run "Improve error handling"   # one task
otto run --no-pr "..."              # keep local branches; push nothing
otto run --agent cursor "..."       # use Cursor for everything
```

Otto works in separate worktrees and does not touch your checkout. It starts from the remote default branch, so uncommitted work is not included. It asks for approval only for high-risk changes, blocking questions and repeated failures. It never merges.

Keep related repositories in the same parent folder to have them found locally. Otto also searches GitHub for repositories with the same owner.

| Exit code | Meaning |
| --- | --- |
| 0 | Finished with no unresolved failures |
| 1 | Otto or a required tool failed |
| 2 | Invalid command or config |
| 3 | Stopped by the user |
| 4 | Human input needed, but no terminal available |
| 5 | Finished with failures you accepted |

## Configuration

Optional. The file is `otto/config.yaml` in your user config folder (`~/Library/Application Support` on macOS, `~/.config` on Linux, `%AppData%` on Windows). These are the defaults:

```yaml
agents:
  implementation: codex
  review: claude
```

Each can be `claude`, `codex` or `cursor`. An agent that is not installed is replaced by one that is. If one agent does both jobs, it uses separate sessions.

## Safety

Otto runs agent-written code and repository scripts with your permissions. Use it only on repositories you trust, or run it in a container.
