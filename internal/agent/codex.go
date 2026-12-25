package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jiaxinnns/otto/internal/proc"
)

// Codex drives the Codex CLI.
type Codex struct{}

// Name is the configuration name.
func (c *Codex) Name() string { return "codex" }

func codexArgs(req Request, schemaFile, answerFile string) []string {
	args := []string{"codex", "exec", "--json", "--output-schema", schemaFile, "-o", answerFile}
	if req.SessionID != "" {
		// A resumed session keeps the sandbox it was started with.
		return append(args, "resume", req.SessionID, "-")
	}
	sandbox := "read-only" // can still read every folder, so ReadDirs needs no flag
	if req.CanEdit {
		sandbox = "workspace-write"
	}
	return append(args, "--sandbox", sandbox, "-")
}

// Run performs one non-interactive call.
func (c *Codex) Run(ctx context.Context, req Request) (Result, error) {
	tmp, err := os.MkdirTemp("", "otto-codex-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(tmp)
	schemaFile, answerFile := filepath.Join(tmp, "schema.json"), filepath.Join(tmp, "answer.json")
	if err := os.WriteFile(schemaFile, req.Schema.JSON(), 0o600); err != nil {
		return Result{}, err
	}
	r, err := proc.Run(ctx, proc.Cmd{
		Dir: req.Dir, Args: codexArgs(req, schemaFile, answerFile), Env: proc.SafeEnv(),
		Stdin: req.Prompt, Timeout: CallTimeout, LogPath: req.LogPath,
	})
	if err != nil {
		return Result{}, err
	}
	if r.TimedOut {
		return Result{}, fmt.Errorf("codex timed out after %s", CallTimeout)
	}
	answer, _ := os.ReadFile(answerFile) // a missing file is reported by parseCodex
	return parseCodex(r, answer)
}

func parseCodex(r proc.Result, answer []byte) (Result, error) {
	res := Result{Usage: Usage{Calls: 1}}
	var failure string
	for _, line := range strings.Split(r.Stdout, "\n") {
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Message  string `json:"message"`
			Error    struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage struct {
				Input  int `json:"input_tokens"`
				Output int `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			res.SessionID = ev.ThreadID
		case "turn.completed":
			res.Usage.Input += ev.Usage.Input
			res.Usage.Output += ev.Usage.Output
			failure = "" // an earlier error was recovered from
		case "turn.failed":
			failure = ev.Error.Message
		case "error":
			failure = ev.Message
		}
	}
	if failure != "" || r.Code != 0 {
		if failure == "" {
			failure = proc.Tail(r.Stderr, 1000)
		}
		if strings.Contains(failure, "401") || strings.Contains(failure, "codex login") {
			return res, fmt.Errorf("%w: run `codex login` (%s)", ErrLogin, failure)
		}
		return res, fmt.Errorf("codex failed (exit %d): %s", r.Code, failure)
	}
	answer = []byte(strings.TrimSpace(string(answer)))
	if !json.Valid(answer) {
		return res, fmt.Errorf("codex returned no structured answer: %s", proc.Tail(string(answer), 1000))
	}
	res.Output = answer
	return res, nil
}
