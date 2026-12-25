package proc

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func skipWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
}

func TestRunReportsExitCodeWithoutError(t *testing.T) {
	skipWindows(t)
	r, err := Run(context.Background(), Cmd{Args: []string{"sh", "-c", "cat; echo bad >&2; exit 3"}, Stdin: "hello"})
	if err != nil || r.Code != 3 || r.Stdout != "hello" || strings.TrimSpace(r.Stderr) != "bad" {
		t.Fatalf("got %+v, %v", r, err)
	}
}

func TestTimeoutKillsGrandchildren(t *testing.T) {
	skipWindows(t)
	marker := filepath.Join(t.TempDir(), "alive")
	start := time.Now()
	r, err := Run(context.Background(), Cmd{
		Args:    []string{"sh", "-c", "(sleep 2; touch " + marker + ") & wait"},
		Timeout: 200 * time.Millisecond,
	})
	if err != nil || !r.TimedOut || r.OK() {
		t.Fatalf("got %+v, %v", r, err)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatal("timeout did not stop the process tree promptly")
	}
	time.Sleep(2300 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("grandchild survived the timeout")
	}
}

func TestCancelReturnsContextError(t *testing.T) {
	skipWindows(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := Run(ctx, Cmd{Args: []string{"sleep", "5"}}); err != context.Canceled {
		t.Fatalf("got %v", err)
	}
}

func TestProgramIsFoundInCommandPath(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mytool"), []byte("#!/bin/sh\necho found\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := Setenv(os.Environ(), "PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r, err := Run(context.Background(), Cmd{Args: []string{"mytool"}, Env: env})
	if err != nil || strings.TrimSpace(r.Stdout) != "found" {
		t.Fatalf("got %+v, %v", r, err)
	}
}

func TestSafeEnvDropsTokens(t *testing.T) {
	t.Setenv("GH_TOKEN", "secret")
	if Getenv(SafeEnv(), "GH_TOKEN") != "" {
		t.Fatal("token leaked")
	}
}
