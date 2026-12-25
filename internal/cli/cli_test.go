package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jiaxinnns/otto/internal/run"
	"github.com/jiaxinnns/otto/internal/workflow"
)

func TestExitCodes(t *testing.T) {
	for want, err := range map[int]error{
		0: nil, 1: errors.New("x"), 2: usageError{errors.New("x")}, 3: run.ErrStopped,
		4: fmt.Errorf("wrapped: %w", workflow.ErrNeedsHuman), 5: errors.Join(errReported, run.ErrAccepted),
	} {
		if got := exitCode(err); got != want {
			t.Errorf("%v: got %d, want %d", err, got, want)
		}
	}
	if exitCode(context.Canceled) != exitStopped {
		t.Error("Ctrl-C should count as stopped by the user")
	}
}

func TestConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	c, err := loadConfig(path)
	if err != nil || c.Agents.Implementation != "codex" || c.Agents.Review != "claude" {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	if err := os.WriteFile(path, []byte("agents:\n  implementation: claude\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err = loadConfig(path); err != nil || c.Agents.Implementation != "claude" || c.Agents.Review != "claude" {
		t.Fatalf("got %+v, %v", c, err)
	}
	if err := os.WriteFile(path, []byte("agent:\n  review: claude\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadConfig(path); exitCode(err) != exitUsage {
		t.Errorf("typo accepted: %v", err)
	}
}

func TestOneInstalledAgentDoesBothJobs(t *testing.T) {
	c, _ := loadConfig("does-not-exist")
	worker, reviewer, notes, err := pickAgents(c, func(n string) bool { return n == "claude" })
	if err != nil || worker.Name() != "claude" || reviewer.Name() != "claude" || worker == reviewer || len(notes) != 2 {
		t.Fatalf("got %v %v %v %v", worker, reviewer, notes, err)
	}
	if _, _, _, err := pickAgents(c, func(string) bool { return false }); err == nil {
		t.Error("ran without any agent")
	}
}

func TestPrompts(t *testing.T) {
	var out strings.Builder
	ui := newTerminal(strings.NewReader("what\nc\nsmaller steps\nc\n"), &out, true)
	ctx := context.Background()
	d, comment, err := ui.Approve(ctx, "acme/app", "details")
	if err != nil || d != workflow.ChangePlan || comment != "smaller steps" {
		t.Fatalf("got %v %q %v", d, comment, err)
	}
	// "c" is not offered here, and input then ends, which must not count as an answer.
	if _, err := ui.Escalate(ctx, "acme/app", "reason", false); !errors.Is(err, workflow.ErrNeedsHuman) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(out.String(), "[c]ontinue") {
		t.Error("offered to accept failures")
	}
}

func TestNoTerminalNeverApproves(t *testing.T) {
	ui := newTerminal(strings.NewReader("a\n"), io.Discard, false)
	if _, _, err := ui.Approve(context.Background(), "acme/app", ""); !errors.Is(err, workflow.ErrNeedsHuman) {
		t.Fatalf("got %v", err)
	}
}
