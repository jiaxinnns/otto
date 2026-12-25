// Package agent runs coding-agent CLIs behind one interface.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// CallTimeout is the longest a single agent call may take.
const CallTimeout = 30 * time.Minute

// Agent is a coding agent that Otto can call.
type Agent interface {
	Name() string
	Run(ctx context.Context, req Request) (Result, error)
}

// Request is one agent call.
type Request struct {
	Stage     string   // used for progress and log names
	Dir       string   // worktree to run in
	ReadDirs  []string // other folders the agent may read
	Prompt    string   // sent through stdin
	Schema    *Schema  // the final answer must match this
	CanEdit   bool     // false for assess, plan, impact and review
	SessionID string   // set only when continuing for a repair
	LogPath   string
}

// Result is a finished call. Output has not been validated yet; use Schema.Decode.
type Result struct {
	Output    json.RawMessage
	SessionID string
	Usage     Usage
}

// Usage counts tokens, and cost where the CLI reports it.
type Usage struct {
	Calls   int
	Input   int
	Output  int
	CostUSD float64
}

// Add accumulates another call.
func (u *Usage) Add(o Usage) {
	u.Calls += o.Calls
	u.Input += o.Input
	u.Output += o.Output
	u.CostUSD += o.CostUSD
}

// ErrLogin means the CLI's saved login was rejected. Retrying cannot help.
var ErrLogin = errors.New("agent login rejected")

// New returns the adapter for a configured agent name.
func New(name string) (Agent, error) {
	switch name {
	case "claude":
		return &Claude{}, nil
	case "codex":
		return &Codex{}, nil
	case "cursor":
		return &Cursor{}, nil
	}
	return nil, fmt.Errorf("unknown agent %q (use %s)", name, strings.Join(Names, ", "))
}

// Names lists the supported agents.
var Names = []string{"claude", "codex", "cursor"}

// Installed reports whether an agent's CLI is on PATH.
func Installed(name string) bool {
	if name == "cursor" { // the "cursor" command is the editor, not the agent
		return onPath("cursor-agent") || onPath("agent")
	}
	return onPath(name)
}

func onPath(program string) bool { _, err := exec.LookPath(program); return err == nil }
