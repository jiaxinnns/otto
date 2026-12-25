package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jiaxinnns/otto/internal/proc"
)

// Claude drives the Claude Code CLI.
type Claude struct {
	spent map[string]float64 // running cost total per session
}

// Name is the configuration name.
func (c *Claude) Name() string { return "claude" }

func claudeArgs(req Request) []string {
	args := []string{"claude", "-p", "--output-format", "json", "--json-schema", string(req.Schema.JSON())}
	if req.CanEdit {
		args = append(args,
			"--permission-mode", "acceptEdits",
			"--allowedTools", "Bash,Read,Edit,Write,Grep,Glob",
			"--disallowedTools", "Bash(git push *),Bash(git commit *),Bash(gh *)")
	} else {
		// Without MCP servers, a read-only call has nothing it could write with.
		args = append(args, "--permission-mode", "dontAsk", "--tools", "Read,Grep,Glob", "--strict-mcp-config")
	}
	for _, d := range req.ReadDirs {
		args = append(args, "--add-dir", d)
	}
	if req.SessionID != "" {
		args = append(args, "--resume", req.SessionID)
	}
	return args
}

// Run performs one non-interactive call.
func (c *Claude) Run(ctx context.Context, req Request) (Result, error) {
	r, err := proc.Run(ctx, proc.Cmd{
		Dir: req.Dir, Args: claudeArgs(req), Env: proc.SafeEnv(),
		Stdin: req.Prompt, Timeout: CallTimeout, LogPath: req.LogPath,
	})
	if err != nil {
		return Result{}, err
	}
	if r.TimedOut {
		return Result{}, fmt.Errorf("claude timed out after %s", CallTimeout)
	}
	res, total, err := parseClaude(r)
	if res.SessionID != "" {
		// A resumed session reports the cost of the whole conversation.
		if c.spent == nil {
			c.spent = map[string]float64{}
		}
		res.Usage.CostUSD = total
		if prev := c.spent[req.SessionID]; req.SessionID != "" && total >= prev {
			res.Usage.CostUSD = total - prev
		}
		c.spent[res.SessionID] = total
	}
	return res, err
}

func parseClaude(r proc.Result) (Result, float64, error) {
	var out struct {
		IsError    bool            `json:"is_error"`
		APIStatus  int             `json:"api_error_status"`
		Result     string          `json:"result"`
		SessionID  string          `json:"session_id"`
		Cost       float64         `json:"total_cost_usd"`
		Structured json.RawMessage `json:"structured_output"`
		Usage      struct {
			Input       int `json:"input_tokens"`
			CacheCreate int `json:"cache_creation_input_tokens"`
			CacheRead   int `json:"cache_read_input_tokens"`
			Output      int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(r.Stdout)), &out); err != nil {
		return Result{}, 0, fmt.Errorf("claude exited with %d and no readable result: %s", r.Code, proc.Tail(r.Output(), 1000))
	}
	res := Result{
		Output:    out.Structured,
		SessionID: out.SessionID,
		Usage:     Usage{Calls: 1, Input: out.Usage.Input + out.Usage.CacheCreate + out.Usage.CacheRead, Output: out.Usage.Output},
	}
	// "subtype" can say success on a failed call, so only is_error counts.
	switch {
	case out.APIStatus == 401 || out.APIStatus == 403:
		return res, out.Cost, fmt.Errorf("%w: run `claude auth login` (%s)", ErrLogin, proc.Tail(out.Result, 300))
	case out.IsError || r.Code != 0:
		return res, out.Cost, fmt.Errorf("claude failed (exit %d): %s", r.Code, proc.Tail(out.Result, 1000))
	case len(out.Structured) == 0 || string(out.Structured) == "null":
		return res, out.Cost, fmt.Errorf("claude returned no structured answer: %s", proc.Tail(out.Result, 1000))
	}
	return res, out.Cost, nil
}
