package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/jiaxinnns/otto/internal/workflow"
)

// terminal asks questions line by line. It implements workflow.Human.
type terminal struct {
	out         io.Writer
	interactive bool
	lines       chan string // closed at end of input
}

func newTerminal(in io.Reader, out io.Writer, interactive bool) *terminal {
	t := &terminal{out: out, interactive: interactive, lines: make(chan string)}
	if interactive {
		// Reading in the background lets Ctrl-C interrupt a prompt.
		go func() {
			defer close(t.lines)
			s := bufio.NewScanner(in)
			s.Buffer(nil, 1<<20)
			for s.Scan() {
				t.lines <- s.Text()
			}
		}()
	}
	return t
}

func (t *terminal) read(ctx context.Context, prompt string) (string, error) {
	if !t.interactive {
		return "", workflow.ErrNeedsHuman
	}
	fmt.Fprint(t.out, prompt)
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case line, ok := <-t.lines:
		if !ok {
			return "", workflow.ErrNeedsHuman
		}
		return strings.TrimSpace(line), nil
	}
}

// choose repeats a prompt until the answer starts with one of the keys.
func (t *terminal) choose(ctx context.Context, prompt, keys string) (byte, error) {
	for {
		line, err := t.read(ctx, prompt)
		if err != nil {
			return 0, err
		}
		if line = strings.ToLower(line); line != "" && strings.IndexByte(keys, line[0]) >= 0 {
			return line[0], nil
		}
	}
}

func (t *terminal) Progress(repo string, stage workflow.State, message string) {
	fmt.Fprintf(t.out, "[%s] %-10s %s\n", repo, stage, strings.TrimSpace(message))
}

func (t *terminal) Ask(ctx context.Context, repo string, questions []string) ([]string, error) {
	fmt.Fprintf(t.out, "\n[%s] The answers to these questions change the implementation:\n", repo)
	answers := make([]string, len(questions))
	for i, q := range questions {
		a, err := t.read(ctx, fmt.Sprintf("  %d. %s\n  > ", i+1, q))
		if err != nil {
			return nil, err
		}
		answers[i] = a
	}
	return answers, nil
}

func (t *terminal) Approve(ctx context.Context, repo, details string) (workflow.Decision, string, error) {
	fmt.Fprintf(t.out, "\n[%s] Approval needed\n%s\n", repo, details)
	key, err := t.choose(ctx, "Approve? [a]pprove  [c]hange  [r]eject > ", "acr")
	if err != nil {
		return 0, "", err
	}
	switch key {
	case 'a':
		return workflow.Approved, "", nil
	case 'c':
		comment, err := t.read(ctx, "What should change? > ")
		return workflow.ChangePlan, comment, err
	}
	return workflow.Rejected, "", nil
}

func (t *terminal) Escalate(ctx context.Context, repo, reason string, canAccept bool) (workflow.Choice, error) {
	fmt.Fprintf(t.out, "\n[%s] Otto needs a decision\n%s\n", repo, reason)
	prompt, keys := "[t]ry once more  [s]top > ", "ts"
	if canAccept {
		prompt, keys = "[t]ry once more  [c]ontinue and report the failures  [s]top > ", "tcs"
	}
	key, err := t.choose(ctx, prompt, keys)
	if err != nil {
		return 0, err
	}
	return map[byte]workflow.Choice{'t': workflow.TryAgain, 'c': workflow.AcceptFailures, 's': workflow.StopTask}[key], nil
}
