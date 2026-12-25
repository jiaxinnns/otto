package candidate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jiaxinnns/otto/internal/proc"
)

func project(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func need(t *testing.T, tools ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
}

func prepare(t *testing.T, dir string, ups ...*Upstream) *Env {
	t.Helper()
	env, err := Prepare(context.Background(), dir, filepath.Join(t.TempDir(), "tools"), t.TempDir(), ups)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func output(t *testing.T, env *Env, dir string, args ...string) string {
	t.Helper()
	env.Reset()
	r, err := proc.Run(context.Background(), proc.Cmd{Dir: dir, Args: args, Env: env.Vars})
	if err != nil || !r.OK() {
		t.Fatalf("%v: %v\n%s", args, err, r.Output())
	}
	return strings.TrimSpace(r.Stdout)
}

const build = "[build-system]\nrequires = ['setuptools']\nbuild-backend = 'setuptools.build_meta'\n"

func TestPythonChain(t *testing.T) {
	need(t, "python3")
	if testing.Short() {
		t.Skip("downloads build tools")
	}
	lib := &Upstream{Repo: "acme/lib", Dir: project(t, map[string]string{
		"pyproject.toml": build + "[project]\nname = 'acme-otto-lib'\nversion = '2.0'\n[tool.setuptools]\npy-modules = ['acme_lib']\n",
		"acme_lib.py":    "VALUE = 'candidate'\n",
	})}
	cli := &Upstream{Repo: "acme/cli", Ups: []*Upstream{lib}, Dir: project(t, map[string]string{
		"pyproject.toml": build + "[project]\nname = 'acme-otto-cli'\nversion = '1.0'\ndependencies = ['acme_otto_lib>=2']\n[project.scripts]\nacme-cli = 'acme_cli:main'\n[tool.setuptools]\npy-modules = ['acme_cli']\n",
		"acme_cli.py":    "import acme_lib\ndef main(): print(acme_lib.VALUE)\n",
	})}

	// The CLI's own tests use the unreleased library.
	env := prepare(t, cli.Dir, lib)
	if got := output(t, env, cli.Dir, "python", "-c", "import acme_lib; print(acme_lib.VALUE)"); got != "candidate" {
		t.Errorf("got %q", got)
	}
	if ok, why := env.Proven(context.Background(), cli.Dir, "acme/lib"); !ok {
		t.Error(why)
	}

	// A repository without Python only calls the CLI, which still needs the library.
	scripts := project(t, map[string]string{"run.sh": "acme-cli\n"})
	env = prepare(t, scripts, cli)
	if got := output(t, env, scripts, "sh", "run.sh"); got != "candidate" {
		t.Errorf("got %q", got)
	}
	if ok, why := env.Proven(context.Background(), scripts, "acme/cli"); !ok {
		t.Error(why)
	}
	output(t, env, scripts, "true")
	if ok, _ := env.Proven(context.Background(), scripts, "acme/cli"); ok {
		t.Error("proof given although the command never ran")
	}
}

func TestPythonPinIsForcedAndNoted(t *testing.T) {
	need(t, "python3")
	if testing.Short() {
		t.Skip("downloads packages")
	}
	// A candidate of a real package, with a version the consumer's pin excludes.
	lib := &Upstream{Repo: "acme/six", Dir: project(t, map[string]string{
		"pyproject.toml": build + "[project]\nname = 'six'\nversion = '99.0'\n[tool.setuptools]\npy-modules = ['six']\n",
		"six.py":         "VALUE = 'candidate'\n",
	})}
	app := project(t, map[string]string{"requirements.txt": "six==1.16.0\n"})
	env := prepare(t, app, lib)
	if ok, why := env.Proven(context.Background(), app, "acme/six"); ok {
		t.Log(why)
	} else {
		t.Error(why)
	}
	if got := output(t, env, app, "python", "-c", "import six; print(six.VALUE)"); got != "candidate" {
		t.Errorf("got %q", got)
	}
}

func TestNodeCopyFromElsewhereIsNotProven(t *testing.T) {
	dir := project(t, map[string]string{"node_modules/.package-lock.json": `{"packages":{
		"node_modules/lib":{"resolved":"file:../tools/pack-lib/lib-1.0.0.tgz"},
		"node_modules/x/node_modules/lib":{"resolved":"https://registry.npmjs.org/lib/-/lib-0.9.0.tgz"}}}`})
	s := &substitution{node: "lib", tgz: filepath.Join("tools", "pack-lib", "lib-1.0.0.tgz")}
	if ok, why := proveNode(dir, s); ok || !strings.Contains(why, "registry") {
		t.Errorf("got %t, %s", ok, why)
	}
}

func TestGoCommand(t *testing.T) {
	need(t, "go")
	tool := &Upstream{Repo: "acme/tool", Dir: project(t, map[string]string{
		"go.mod": "module example.com/tool\n\ngo 1.21\n", "cmd/acme-tool/main.go": "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"candidate\") }\n",
	})}
	dir := project(t, map[string]string{"run.sh": "acme-tool\n"})
	env := prepare(t, dir, tool)
	if got := output(t, env, dir, "sh", "run.sh"); got != "candidate" {
		t.Errorf("got %q", got)
	}
	if ok, why := env.Proven(context.Background(), dir, "acme/tool"); !ok {
		t.Error(why)
	}
}

func TestUnsupportedDependencyIsNotProven(t *testing.T) {
	up := &Upstream{Repo: "acme/data", Dir: project(t, map[string]string{"data.csv": "1\n"})}
	dir := project(t, map[string]string{"README.md": "x"})
	env := prepare(t, dir, up)
	if ok, why := env.Proven(context.Background(), dir, "acme/data"); ok || !strings.Contains(why, "no supported way") {
		t.Errorf("got %t, %s", ok, why)
	}
}
