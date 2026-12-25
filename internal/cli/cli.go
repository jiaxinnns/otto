// Package cli defines Otto's commands, prompts and exit codes.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"golang.org/x/term"

	"github.com/jiaxinnns/otto/internal/agent"
	"github.com/jiaxinnns/otto/internal/run"
	"github.com/jiaxinnns/otto/internal/workflow"
)

// Exit codes.
const (
	exitOK         = 0
	exitFailed     = 1
	exitUsage      = 2
	exitStopped    = 3
	exitNeedsHuman = 4
	exitAccepted   = 5
)

type usageError struct{ error }

// Config is the optional configuration file.
type Config struct {
	Agents struct {
		Implementation string `yaml:"implementation"`
		Review         string `yaml:"review"`
	} `yaml:"agents"`
}

func configPath() (string, error) {
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "otto", "config.yaml"), err
}

func loadConfig(path string) (Config, error) {
	var c Config
	c.Agents.Implementation, c.Agents.Review = "codex", "claude"
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return c, usageError{fmt.Errorf("%s: %w", path, err)}
	}
	return c, nil
}

// pickAgents returns the configured agents. An agent that is not installed is
// replaced by one that is.
func pickAgents(c Config, installed func(string) bool) (worker, reviewer agent.Agent, notes []string, err error) {
	names := []string{c.Agents.Implementation, c.Agents.Review}
	for i, n := range names {
		if _, err := agent.New(n); err != nil {
			return nil, nil, nil, usageError{err}
		}
		if installed(n) {
			continue
		}
		other := slices.IndexFunc(agent.Names, installed)
		if other < 0 {
			return nil, nil, nil, errors.New("no coding agent found; install Claude Code, Codex or the Cursor CLI and log in")
		}
		names[i] = agent.Names[other]
		notes = append(notes, fmt.Sprintf("%s is not installed, so %s did its work.", n, names[i]))
	}
	if names[0] == names[1] {
		notes = append(notes, names[0]+" both wrote and reviewed the code, in separate sessions.")
	}
	worker, _ = agent.New(names[0]) // both names were checked above
	reviewer, _ = agent.New(names[1])
	return worker, reviewer, notes, nil
}

// flags are the options shared by all commands.
type flags struct {
	noPR  bool
	agent string
}

func onPath(program string) bool { _, err := exec.LookPath(program); return err == nil }

// Main runs Otto and returns the process exit code.
func Main(version string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	ui := newTerminal(os.Stdin, os.Stdout, interactive)
	err := command(ui, version).ExecuteContext(ctx)
	if err != nil && !errors.Is(err, errReported) {
		fmt.Fprintln(os.Stderr, "otto:", err)
	}
	return exitCode(err)
}

func exitCode(err error) int {
	var usage usageError
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, &usage):
		return exitUsage
	case errors.Is(err, workflow.ErrNeedsHuman):
		return exitNeedsHuman
	case errors.Is(err, run.ErrStopped), errors.Is(err, context.Canceled):
		return exitStopped
	case errors.Is(err, run.ErrAccepted):
		return exitAccepted
	}
	return exitFailed
}

// errReported marks errors that were already shown to the user.
var errReported = errors.New("reported")

func command(ui *terminal, version string) *cobra.Command {
	var opts flags
	root := &cobra.Command{
		Use:           "otto",
		Short:         "Turn a development task into tested, reviewed draft pull requests",
		Version:       version,
		SilenceErrors: true,
		SilenceUsage:  true,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usageError{fmt.Errorf("unknown command %q; to start a task use: otto run %q", args[0], strings.Join(args, " "))}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !ui.interactive {
				return usageError{errors.New(`no terminal; use: otto run "task"`)}
			}
			var last error
			for {
				task, err := ui.read(cmd.Context(), "Task (empty to quit)> ")
				if err != nil && !errors.Is(err, workflow.ErrNeedsHuman) {
					return err
				}
				if task == "" {
					return last
				}
				last = start(cmd.Context(), ui, task, opts)
				if cmd.Context().Err() != nil {
					return last
				}
			}
		},
	}
	root.PersistentFlags().BoolVar(&opts.noPR, "no-pr", false, "keep the result as local branches instead of pushing and opening draft PRs")
	root.PersistentFlags().StringVar(&opts.agent, "agent", "", "use one agent for everything: "+strings.Join(agent.Names, ", "))
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	root.AddCommand(&cobra.Command{
		Use:   "run <task>",
		Short: "Work on one task in the current repository",
		Args: func(_ *cobra.Command, args []string) error {
			if strings.TrimSpace(strings.Join(args, " ")) == "" {
				return usageError{errors.New(`describe the task, for example: otto run "Improve error handling"`)}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return start(cmd.Context(), ui, strings.Join(args, " "), opts)
		},
	})
	return root
}

// start performs one run and prints its result.
func start(ctx context.Context, ui *terminal, task string, opts flags) error {
	path, err := configPath()
	if err != nil {
		return err
	}
	config, err := loadConfig(path)
	if err != nil {
		return err
	}
	if opts.agent != "" {
		if _, err := agent.New(opts.agent); err != nil {
			return usageError{err}
		}
		if !agent.Installed(opts.agent) {
			return fmt.Errorf("%s is not installed", opts.agent)
		}
		config.Agents.Implementation, config.Agents.Review = opts.agent, opts.agent
	}
	worker, reviewer, notes, err := pickAgents(config, agent.Installed)
	if err != nil {
		return err
	}
	for _, a := range []agent.Agent{worker, reviewer} {
		if c, ok := a.(io.Closer); ok {
			defer c.Close()
		}
	}
	if !onPath("git") {
		return errors.New("git is not installed")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	r := run.New(run.Options{Dir: dir, Goal: task, Worker: worker, Reviewer: reviewer, Human: ui, NoPR: opts.noPR,
		RunsDir: filepath.Join(cache, "otto", "runs"), Notes: notes})
	err = r.Execute(ctx)
	if len(r.Tasks) == 0 {
		return err
	}

	fmt.Fprintln(ui.out)
	for _, t := range r.Tasks {
		result := string(t.State)
		if t.PR != "" {
			result = t.PR
		} else if t.PRError != "" {
			result = "no PR: " + t.PRError
		} else if t.State == workflow.Ready && t.HasChanges() {
			result = "branch " + t.Branch + " in " + t.Repo.Dir
		} else if t.State == workflow.Ready {
			result = "no changes needed"
		}
		fmt.Fprintf(ui.out, "%s: %s\n", t.Repo.Name, result)
	}
	if err != nil {
		fmt.Fprintf(ui.out, "Otto: %v\n", err)
		if !errors.Is(err, run.ErrAccepted) {
			fmt.Fprintf(ui.out, "Files were kept in %s\n", r.Dir)
		}
		err = errors.Join(errReported, err)
	}
	fmt.Fprintf(ui.out, "Report: %s\n", r.ReportPath())
	return err
}
