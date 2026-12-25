package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jiaxinnns/otto/internal/proc"
)

// Cursor drives the Cursor CLI. Call Close when the run is over.
type Cursor struct {
	configDir string
}

// Name is the configuration name.
func (c *Cursor) Name() string { return "cursor" }

func cursorArgs(req Request) []string {
	args := []string{cursorProgram(), "-p", "--output-format", "json", "--trust"}
	if req.CanEdit {
		args = append(args, "--force") // deny rules still apply
	} else {
		args = append(args, "--mode", "ask")
	}
	for _, d := range req.ReadDirs {
		args = append(args, "--add-dir", d)
	}
	if req.SessionID != "" {
		args = append(args, "--resume", req.SessionID)
	}
	return args
}

// The CLI installs itself under both names. "agent" is the newer one, but
// another program could also use it.
func cursorProgram() string {
	if onPath("cursor-agent") {
		return "cursor-agent"
	}
	return "agent"
}

// Run performs one non-interactive call. The CLI cannot enforce an answer
// format, so the schema goes into the prompt and a bad reply gets one cheap
// follow-up in the same session.
func (c *Cursor) Run(ctx context.Context, req Request) (Result, error) {
	if err := c.prepare(); err != nil {
		return Result{}, err
	}
	const format = "Your final message must be only a JSON object that matches this JSON Schema, with no other text and no code fence:\n%s\n"
	req.Prompt += "\n## Answer format\n" + fmt.Sprintf(format, req.Schema.JSON())
	res, err := c.once(ctx, req)
	if err != nil || req.Schema.accepts(res.Output) || res.SessionID == "" {
		return res, err
	}
	req.SessionID = res.SessionID
	req.LogPath = strings.TrimSuffix(req.LogPath, ".log") + "-format.log"
	req.Prompt = "Your last message was not in the required format. Do not do any more work. " + fmt.Sprintf(format, req.Schema.JSON())
	again, err := c.once(ctx, req)
	again.Usage.Add(res.Usage)
	return again, err
}

func (c *Cursor) once(ctx context.Context, req Request) (Result, error) {
	env := proc.Setenv(proc.SafeEnv(), "CURSOR_CONFIG_DIR", c.configDir)
	// Deny rules match the command text, so also break pushing in Git itself.
	env = proc.Setenv(env, "GIT_CONFIG_COUNT", "1")
	env = proc.Setenv(env, "GIT_CONFIG_KEY_0", "remote.origin.pushurl")
	env = proc.Setenv(env, "GIT_CONFIG_VALUE_0", "otto-does-the-pushing")
	r, err := proc.Run(ctx, proc.Cmd{
		Dir: req.Dir, Args: cursorArgs(req), Env: env,
		Stdin: req.Prompt, Timeout: CallTimeout, LogPath: req.LogPath,
	})
	if err != nil {
		return Result{}, err
	}
	if r.TimedOut {
		return Result{}, fmt.Errorf("cursor timed out after %s", CallTimeout)
	}
	return parseCursor(r, req.Schema)
}

// prepare creates a private config folder: the user's settings plus rules that
// keep the agent from committing and publishing. Sessions are stored in it too,
// so every call in a run must use the same one.
func (c *Cursor) prepare() error {
	if c.configDir != "" {
		return nil
	}
	settings := map[string]any{"version": 1}
	source := os.Getenv("CURSOR_CONFIG_DIR")
	if source == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		source = filepath.Join(home, ".cursor")
	}
	if b, err := os.ReadFile(filepath.Join(source, "cli-config.json")); err == nil {
		if err := json.Unmarshal(b, &settings); err != nil {
			return fmt.Errorf("read Cursor CLI settings: %w", err)
		}
	}
	permissions, _ := settings["permissions"].(map[string]any)
	if permissions == nil {
		permissions = map[string]any{"allow": []any{}}
	}
	deny, _ := permissions["deny"].([]any)
	permissions["deny"] = append(deny, "Shell(git push)", "Shell(git commit)", "Shell(gh)")
	settings["permissions"] = permissions

	b, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "otto-cursor-")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "cli-config.json"), b, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	c.configDir = dir
	return nil
}

// Close deletes the private config folder and the sessions in it.
func (c *Cursor) Close() error {
	dir := c.configDir
	c.configDir = ""
	if dir == "" {
		return nil
	}
	return os.RemoveAll(dir)
}

var cursorLogin = regexp.MustCompile(`(?i)api key is invalid|not logged in|authentication required|unauthenticated|agent login`)

func parseCursor(r proc.Result, schema *Schema) (Result, error) {
	var out struct {
		IsError   bool   `json:"is_error"`
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
		Usage     struct {
			Input      int `json:"inputTokens"`
			Output     int `json:"outputTokens"`
			CacheRead  int `json:"cacheReadTokens"`
			CacheWrite int `json:"cacheWriteTokens"`
		} `json:"usage"`
	}
	// On failure the CLI prints a message instead of JSON.
	if err := json.Unmarshal([]byte(strings.TrimSpace(r.Stdout)), &out); err != nil || r.Code != 0 {
		text := proc.Tail(r.Output(), 1000)
		if cursorLogin.MatchString(text) {
			return Result{}, fmt.Errorf("%w: run `agent login` (%s)", ErrLogin, text)
		}
		return Result{}, fmt.Errorf("cursor failed (exit %d): %s", r.Code, text)
	}
	res := Result{
		SessionID: out.SessionID,
		Usage:     Usage{Calls: 1, Input: out.Usage.Input + out.Usage.CacheRead + out.Usage.CacheWrite, Output: out.Usage.Output},
	}
	if out.IsError {
		return res, fmt.Errorf("cursor failed: %s", proc.Tail(out.Result, 1000))
	}
	res.Output = findJSON(out.Result, schema)
	return res, nil
}

// findJSON returns the last object in text that matches the schema. The CLI
// joins the agent's progress messages and final answer without a separator. If
// nothing matches, it returns the last object so that the error can be specific.
func findJSON(text string, schema *Schema) json.RawMessage {
	var last, match json.RawMessage
	for i := 0; i < len(text); i++ {
		if text[i] != '{' {
			continue
		}
		var raw json.RawMessage
		d := json.NewDecoder(strings.NewReader(text[i:]))
		if d.Decode(&raw) != nil {
			continue
		}
		last = bytes.Clone(raw)
		if schema.accepts(raw) {
			match = last
		}
		i += int(d.InputOffset()) - 1
	}
	if match != nil {
		return match
	}
	return last
}
