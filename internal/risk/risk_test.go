package risk

import (
	"fmt"
	"testing"
)

func TestRulesOnlyRaise(t *testing.T) {
	many := func(n int) (out []string) {
		for i := range n {
			out = append(out, fmt.Sprintf("src/f%d.go", i))
		}
		return
	}
	cases := []struct {
		name string
		in   Input
		want Tier
	}{
		{"plain", Input{Paths: []string{"src/util.py"}}, Low},
		{"agent score kept", Input{Consequence: High, Paths: []string{"README.md"}}, High},
		{"auth", Input{Paths: []string{"src/userAuth.ts"}}, High},
		{"author is not auth", Input{Paths: []string{"src/author.py", "docs/authoring.md"}}, Low},
		{"migration", Input{Paths: []string{"db/migrations/001.sql"}}, High},
		{"ci", Input{Paths: []string{".github/workflows/test.yml"}}, High},
		{"deploy folder", Input{Paths: []string{"deploy/prod.yaml"}}, High},
		{"deploy in a file name", Input{Paths: []string{"src/deploy_cli.py"}}, Low},
		{"10 files", Input{Paths: many(10), Lines: 400}, Low},
		{"11 files", Input{Paths: many(11)}, Medium},
		{"31 files", Input{Paths: many(31)}, High},
		{"401 lines", Input{Lines: 401}, Medium},
		{"1501 lines", Input{Lines: 1501}, High},
		{"interface", Input{PublicInterface: true}, Medium},
		{"dependency", Input{NewDependency: true}, Medium},
		{"rule cannot lower", Input{Scope: High, NewDependency: true}, High},
	}
	for _, c := range cases {
		if got, why := Assess(c.in); got != c.want {
			t.Errorf("%s: got %s (%v), want %s", c.name, got, why, c.want)
		}
	}
}

func TestUnplanned(t *testing.T) {
	got := Unplanned([]string{"src/a.py", "docs/", "tests/*.py", "lib/**"},
		[]string{"src/a.py", "docs/x/y.md", "tests/t.py", "lib/z/q.py", "src/b.py", "package-lock.json"})
	if len(got) != 1 || got[0] != "src/b.py" {
		t.Fatalf("got %v", got)
	}
}
