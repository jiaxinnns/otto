package verify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConfirm(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"package.json":    `{"name":"x","scripts":{"test":"node --test","lint":"eslint .","ship":"npm publish"}}`,
		"Makefile":        "check: deps\n\tpytest -q\n\nout:\n\tgit push origin main\n",
		"pyproject.toml":  "[project]\nname='x'\n",
		"AGENTS.md":       "Run `ruff check src` and\n`./scripts/it.sh fast`.",
		"tests/test_a.py": "", "scripts/it.sh": "",
	})
	cases := []struct {
		command, source string
		ok              bool
	}{
		{"npm test", "package.json", true},
		{"npm run lint", "package.json", true},
		{"npm run missing", "package.json", false},
		{"npm run ship", "package.json", false},
		{"npm install evil", "package.json", false},
		{"npm test", "AGENTS.md", false},
		{"make check", "Makefile", true},
		{"make nothing", "Makefile", false},
		{"make out", "Makefile", false},
		{"python -m pytest tests/test_a.py", "pyproject.toml", true},
		{"python -m pytest tests/test_a.py::test_x", "pyproject.toml", true},
		{"python -m pytest tests/missing.py", "pyproject.toml", false},
		{"python -m pytest ../outside.py", "pyproject.toml", false},
		{"ruff check src", "AGENTS.md", true},
		{"./scripts/it.sh fast", "AGENTS.md", true},
		{"ruff format", "AGENTS.md", false},
		{"curl example.com", "AGENTS.md", false},
		{"sh -c ls", "AGENTS.md", false},
		{"git push", "Makefile", false},
		{"npm test", "missing.json", false},
		{"npm test", "../package.json", false},
	}
	for _, c := range cases {
		err := Confirm(dir, Check{Args: strings.Fields(c.command), Source: c.source})
		if (err == nil) != c.ok {
			t.Errorf("%s from %s: got %v, want ok=%t", c.command, c.source, err, c.ok)
		}
	}
}

func TestRankMatchesDesignExample(t *testing.T) {
	checks := []Check{
		{Name: "downstream e2e", Args: []string{"d"}, Kind: "e2e", Relevance: 2, Risk: 3},
		{Name: "downstream config", Args: []string{"b"}, Kind: "integration", Relevance: 2, Risk: 3},
		{Name: "own integration", Args: []string{"c"}, Kind: "integration", Relevance: 3, Risk: 2},
		{Name: "other units", Args: []string{"a"}, Kind: "unit", Relevance: 1, Risk: 2},
	}
	order := func(m map[string]time.Duration) string {
		var out []string
		for _, c := range Rank(checks, m) {
			out = append(out, c.Args[0])
		}
		return strings.Join(out, "")
	}
	if got := order(nil); got != "abcd" {
		t.Errorf("got %s", got)
	}
	if got := order(map[string]time.Duration{checks[0].Key(): 30 * time.Second}); got != "dabc" {
		t.Errorf("measured time ignored: %s", got)
	}
}

func TestMandatoryIsDecidedByGo(t *testing.T) {
	for _, c := range []struct {
		check Check
		want  bool
	}{
		{Check{Repo: "a/x", Kind: "lint", Relevance: 1}, true},
		{Check{Repo: "a/x", Kind: "unit", Relevance: 3}, true},
		{Check{Repo: "a/x", Kind: "unit", Relevance: 2}, false},
		{Check{Repo: "a/x", Kind: "e2e", Relevance: 3}, false},
		{Check{Repo: "a/y", Kind: "unit", Relevance: 3}, false},
	} {
		if got := c.check.Mandatory("a/x"); got != c.want {
			t.Errorf("%+v: got %t", c.check, got)
		}
	}
}

func TestNewFailures(t *testing.T) {
	before := "FAILED tests/a.py::old - x\n1 failed"
	if added, known := NewFailures("FAILED tests/a.py::old - x\nFAILED tests/a.py::new - y", before); !known || len(added) != 1 {
		t.Errorf("got %v %t", added, known)
	}
	if added, known := NewFailures(before, before); !known || len(added) != 0 {
		t.Errorf("got %v %t", added, known)
	}
	if _, known := NewFailures("lint error", "lint error"); known {
		t.Error("claimed to know test names")
	}
}

func TestSignatureIgnoresTimings(t *testing.T) {
	a := Result{Output: "line 10: boom in 0.31s"}
	b := Result{Output: "line 12: boom in 1.7s"}
	if Signature(a) != Signature(b) || Signature(a) == Signature(Result{Output: "other"}) {
		t.Fatal("bad signature")
	}
}
