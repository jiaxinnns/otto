package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jiaxinnns/otto/internal/proc"
)

var answer = Obj(map[string]*Schema{"level": Str("low", "high"), "lines": List(Int())})

func TestSchemaDecode(t *testing.T) {
	var out struct {
		Level string
		Lines []int
	}
	if err := answer.Decode(json.RawMessage(`{"level":"low","lines":[1,2]}`), &out); err != nil || out.Level != "low" || len(out.Lines) != 2 {
		t.Fatalf("got %+v, %v", out, err)
	}
	for _, bad := range []string{
		``, `null`, `[]`, `{"level":"low"}`, `{"level":"medium","lines":[]}`,
		`{"level":"low","lines":[1.5]}`, `{"level":"low","lines":[],"extra":1}`, `{"level":"low","lines":null}`,
	} {
		if err := answer.Decode(json.RawMessage(bad), &out); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// Recorded from Claude Code 2.1.119: subtype says success on a failed call.
const claude401 = `{"type":"result","subtype":"success","is_error":true,"api_error_status":401,"result":"Failed to authenticate. API Error: 401","session_id":"s1","total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0}}`

func TestClaudeRejectedLogin(t *testing.T) {
	if _, _, err := parseClaude(proc.Result{Stdout: claude401}); !errors.Is(err, ErrLogin) {
		t.Fatalf("got %v", err)
	}
}

func TestClaudeResults(t *testing.T) {
	ok := `{"is_error":false,"session_id":"s1","total_cost_usd":0.5,"structured_output":{"level":"low"},"usage":{"input_tokens":3,"cache_read_input_tokens":7,"output_tokens":2}}`
	res, cost, err := parseClaude(proc.Result{Stdout: ok})
	if err != nil || cost != 0.5 || res.Usage.Input != 10 || res.SessionID != "s1" || string(res.Output) != `{"level":"low"}` {
		t.Fatalf("got %+v %v %v", res, cost, err)
	}
	for _, bad := range []string{`{"is_error":true,"result":"x"}`, `{"is_error":false,"result":"no answer"}`, `not json`, ``} {
		if _, _, err := parseClaude(proc.Result{Stdout: bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestClaudePermissions(t *testing.T) {
	read := claudeArgs(Request{Schema: answer})
	if slices.Contains(read, "acceptEdits") || !slices.Contains(read, "Read,Grep,Glob") {
		t.Errorf("read-only call can edit: %v", read)
	}
	edit := strings.Join(claudeArgs(Request{Schema: answer, CanEdit: true, SessionID: "s1"}), " ")
	for _, want := range []string{"Bash(git push *)", "Bash(gh *)", "--resume s1"} {
		if !strings.Contains(edit, want) {
			t.Errorf("missing %q in %s", want, edit)
		}
	}
	if strings.Contains(edit, "--bare") {
		t.Error("--bare would ignore the user's login")
	}
}

func TestCodexResults(t *testing.T) {
	stream := `{"type":"thread.started","thread_id":"t1"}
{"type":"error","message":"reconnecting"}
{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":6}}`
	res, err := parseCodex(proc.Result{Stdout: stream}, []byte(`{"level":"low"}`))
	if err != nil || res.SessionID != "t1" || res.Usage.Output != 6 {
		t.Fatalf("got %+v, %v", res, err)
	}
	if _, err := parseCodex(proc.Result{Stdout: stream}, nil); err == nil {
		t.Error("accepted a missing answer")
	}
	failed := `{"type":"turn.failed","error":{"message":"quota"}}`
	if _, err := parseCodex(proc.Result{Stdout: failed}, []byte(`{}`)); err == nil {
		t.Error("accepted a failed turn")
	}
}

func TestCodexArgs(t *testing.T) {
	if got := strings.Join(codexArgs(Request{}, "s", "a"), " "); !strings.Contains(got, "--sandbox read-only") {
		t.Error(got)
	}
	if got := strings.Join(codexArgs(Request{SessionID: "t1", CanEdit: true}, "s", "a"), " "); !strings.HasSuffix(got, "resume t1 -") {
		t.Error(got)
	}
}

func TestCursorFindsAnswerInProse(t *testing.T) {
	good := `{"level":"low","lines":[1]}`
	for name, text := range map[string]string{
		"recorded shape": "I'll read the note, then answer." + good, // no separator
		"fenced":         "Done:\n```json\n" + good + "\n```",
		"earlier braces": "func main() { x } and {\"other\":1} then " + good,
		"trailing text":  good + " Let me know {if} needed.",
	} {
		if got := findJSON(text, answer); string(got) != good {
			t.Errorf("%s: got %s", name, got)
		}
	}
	if got := findJSON(`only {"level":"huge","lines":[]}`, answer); answer.accepts(got) || len(got) == 0 {
		t.Errorf("got %s", got)
	}
	if got := findJSON("no answer", answer); got != nil {
		t.Errorf("got %s", got)
	}
}

func TestCursorResults(t *testing.T) {
	// Recorded from Cursor CLI 2026.12.23.
	ok := `{"type":"result","subtype":"success","is_error":false,"result":"Checking.{\"level\":\"low\",\"lines\":[]}","session_id":"c1","usage":{"inputTokens":6677,"outputTokens":794,"cacheReadTokens":19456,"cacheWriteTokens":0}}`
	res, err := parseCursor(proc.Result{Stdout: ok}, answer)
	if err != nil || res.SessionID != "c1" || res.Usage.Input != 26133 || !answer.accepts(res.Output) {
		t.Fatalf("got %+v, %v", res, err)
	}
	if _, err := parseCursor(proc.Result{Code: 1, Stderr: "Warning: The provided API key is invalid."}, answer); !errors.Is(err, ErrLogin) {
		t.Errorf("got %v", err)
	}
	if _, err := parseCursor(proc.Result{Code: 1, Stderr: "network down"}, answer); err == nil || errors.Is(err, ErrLogin) {
		t.Errorf("got %v", err)
	}
}

func TestCursorPrivateSettings(t *testing.T) {
	user := t.TempDir()
	original := `{"version":1,"model":{"modelId":"m"},"permissions":{"allow":["Shell(ls)"],"deny":["Shell(rm)"]}}`
	if err := os.WriteFile(filepath.Join(user, "cli-config.json"), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CURSOR_CONFIG_DIR", user)
	c := &Cursor{}
	if err := c.prepare(); err != nil {
		t.Fatal(err)
	}
	dir := c.configDir
	if err := c.prepare(); err != nil || c.configDir != dir {
		t.Error("the folder changed between calls, which would lose sessions")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "cli-config.json"))
	for _, want := range []string{`"modelId":"m"`, "Shell(ls)", "Shell(rm)", "Shell(git push)", "Shell(gh)"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(user, "cli-config.json")); string(b) != original {
		t.Error("changed the user's settings")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("folder left behind")
	}
}

func TestCursorArgs(t *testing.T) {
	if got := strings.Join(cursorArgs(Request{}), " "); !strings.Contains(got, "--mode ask") || strings.Contains(got, "--force") {
		t.Error(got)
	}
	if got := strings.Join(cursorArgs(Request{CanEdit: true, SessionID: "c1"}), " "); !strings.Contains(got, "--force") || !strings.HasSuffix(got, "--resume c1") {
		t.Error(got)
	}
}
