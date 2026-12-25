// Package proc starts subprocesses, enforces timeouts and kills whole process
// trees. Every external command Otto runs goes through here.
package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Cmd describes one command. Args is a program plus arguments, never a shell
// string, so nothing needs quoting.
type Cmd struct {
	Dir     string
	Args    []string
	Env     []string // full environment; nil means Otto's own
	Stdin   string
	Timeout time.Duration // zero means no limit
	LogPath string        // optional file that receives the command and its output
}

// Result is what a finished command produced. A non-zero Code is not an error.
type Result struct {
	Stdout   string
	Stderr   string
	Code     int
	Duration time.Duration
	TimedOut bool
}

// OK reports whether the command finished successfully.
func (r Result) OK() bool { return r.Code == 0 && !r.TimedOut }

// Output joins stdout and stderr for display.
func (r Result) Output() string {
	return strings.TrimSpace(strings.TrimSpace(r.Stdout) + "\n" + strings.TrimSpace(r.Stderr))
}

// Run executes c. It returns an error only if the command could not start or
// the parent context was cancelled.
func Run(ctx context.Context, c Cmd) (Result, error) {
	if len(c.Args) == 0 {
		return Result{}, errors.New("empty command")
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	runCtx := ctx
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}

	program := c.Args[0]
	if c.Env != nil {
		// exec looks programs up in Otto's PATH; checks need the PATH they run with.
		program = lookPath(program, c.Dir, c.Env)
	} else if strings.ContainsAny(program, `/\`) && !filepath.IsAbs(program) {
		program = filepath.Join(c.Dir, program)
	}
	cmd := exec.CommandContext(runCtx, program, c.Args[1:]...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	cmd.Stdin = strings.NewReader(c.Stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second

	start := time.Now()
	release, err := startTree(cmd)
	if err != nil {
		return Result{}, fmt.Errorf("start %s: %w", c.Args[0], err)
	}
	err = cmd.Wait()
	release()

	res := Result{Stdout: stdout.String(), Stderr: stderr.String(), Duration: time.Since(start)}
	if cmd.ProcessState != nil {
		res.Code = cmd.ProcessState.ExitCode()
	}
	res.TimedOut = ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded)
	writeLog(c, res)

	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) && !errors.Is(err, exec.ErrWaitDelay) && !res.TimedOut {
		return res, fmt.Errorf("run %s: %w", c.Args[0], err)
	}
	return res, nil
}

func writeLog(c Cmd, r Result) {
	if c.LogPath == "" {
		return
	}
	if os.MkdirAll(filepath.Dir(c.LogPath), 0o755) != nil {
		return
	}
	text := fmt.Sprintf("$ %s\n(in %s, exit %d, %s, timed out: %t)\n\n--- stdout\n%s\n--- stderr\n%s\n",
		strings.Join(c.Args, " "), c.Dir, r.Code, r.Duration.Round(time.Millisecond), r.TimedOut, r.Stdout, r.Stderr)
	_ = os.WriteFile(c.LogPath, []byte(text), 0o600) // logs are best effort
}

func lookPath(program, dir string, env []string) string {
	if strings.ContainsAny(program, `/\`) {
		if filepath.IsAbs(program) {
			return program
		}
		return filepath.Join(dir, program)
	}
	for _, p := range filepath.SplitList(Getenv(env, "PATH")) {
		if found, err := exec.LookPath(filepath.Join(p, program)); err == nil {
			return found
		}
	}
	return program
}

// Getenv reads a variable from an environment list. The last entry wins.
func Getenv(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		k, v, _ := strings.Cut(env[i], "=")
		if k == key || (envIgnoreCase && strings.EqualFold(k, key)) {
			return v
		}
	}
	return ""
}

// Setenv returns a copy of env with key set to value.
func Setenv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == key || (envIgnoreCase && strings.EqualFold(k, key)) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, key+"="+value)
}

var secretVars = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// SafeEnv is Otto's environment without GitHub tokens, for agents and checks.
func SafeEnv() []string {
	var out []string
next:
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		for _, s := range secretVars {
			if strings.EqualFold(k, s) {
				continue next
			}
		}
		out = append(out, kv)
	}
	return out
}

// Tail returns at most the last n bytes of s, starting on a line boundary.
func Tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return "[...]\n" + s
}
