// Package candidate prepares an environment in which one repository is tested
// against unreleased versions of the repositories it depends on, and proves
// afterwards that those versions were really used.
package candidate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/jiaxinnns/otto/internal/manifest"
	"github.com/jiaxinnns/otto/internal/proc"
)

const installTimeout = 15 * time.Minute

// Upstream is a dependency to substitute. Dir must be disposable, because
// building a package writes into it.
type Upstream struct {
	Repo string
	SHA  string
	Dir  string
	Ups  []*Upstream // its own candidate dependencies
}

// SetupError means dependencies could not be installed or built.
type SetupError struct{ Step, Output string }

func (e *SetupError) Error() string { return e.Step + " failed: " + e.Output }

// Env is a prepared environment.
type Env struct {
	Vars  []string // environment variables for checks
	Notes []string
	ups   map[string]*substitution
}

type substitution struct {
	python string // package name to look up in the environment
	dir    string
	node   string // package name to look up in node_modules
	tgz    string
	calls  string // file that CLI wrappers append to
}

type builder struct {
	ctx   context.Context
	dir   string // repository under test
	tools string // folder for virtual environments, tarballs and wrappers
	log   string
	env   *Env
	step  int

	built  map[string]bool   // upstream folders that are installed and built
	packed map[string]string // upstream folder to npm tarball
}

// Prepare installs dir's dependencies and substitutes ups. tools is recreated.
func Prepare(ctx context.Context, dir, tools, logDir string, ups []*Upstream) (*Env, error) {
	if err := os.RemoveAll(tools); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(tools, "wrap"), 0o755); err != nil {
		return nil, err
	}
	b := &builder{ctx: ctx, dir: dir, tools: tools, log: logDir, env: &Env{Vars: proc.SafeEnv(), ups: map[string]*substitution{}},
		built: map[string]bool{}, packed: map[string]string{}}
	b.env.Vars = proc.Setenv(b.env.Vars, "CI", "1") // no watch modes or prompts
	for _, u := range ups {
		b.env.ups[u.Repo] = &substitution{dir: u.Dir}
	}
	project := manifest.Read(dir)
	if project.IsPython {
		if err := b.python(project, ups); err != nil {
			return b.env, err
		}
	}
	if project.IsNode {
		if err := b.node(project, ups); err != nil {
			return b.env, err
		}
	}
	for _, u := range ups {
		if err := b.commands(u); err != nil {
			return b.env, err
		}
	}
	b.prependPath(filepath.Join(tools, "wrap"))
	return b.env, nil
}

func (b *builder) run(name, dir string, env []string, args ...string) (proc.Result, error) {
	b.step++
	r, err := proc.Run(b.ctx, proc.Cmd{Dir: dir, Args: args, Env: env, Timeout: installTimeout,
		LogPath: filepath.Join(b.log, fmt.Sprintf("setup-%s-%02d.log", filepath.Base(b.tools), b.step))})
	if err != nil {
		if b.ctx.Err() != nil {
			return r, b.ctx.Err()
		}
		return r, &SetupError{Step: name, Output: err.Error()}
	}
	if !r.OK() {
		return r, &SetupError{Step: name, Output: proc.Tail(r.Output(), 3000)}
	}
	return r, nil
}

func (b *builder) prependPath(dir string) {
	b.env.Vars = proc.Setenv(b.env.Vars, "PATH", dir+string(os.PathListSeparator)+proc.Getenv(b.env.Vars, "PATH"))
}

// Python.

func venvBin(venv string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(venv, "Scripts")
	}
	return filepath.Join(venv, "bin")
}

func (b *builder) venv(path string) (python string, err error) {
	base := "python3"
	if runtime.GOOS == "windows" {
		base = "python"
	}
	if _, err := b.run("create virtual environment", b.tools, b.env.Vars, base, "-m", "venv", path); err != nil {
		return "", err
	}
	return filepath.Join(venvBin(path), "python"), nil
}

func (b *builder) python(p *manifest.Project, ups []*Upstream) error {
	venv := filepath.Join(b.tools, "venv")
	py, err := b.venv(venv)
	if err != nil {
		return err
	}
	b.env.Vars = proc.Setenv(b.env.Vars, "VIRTUAL_ENV", venv)
	b.prependPath(venvBin(venv))

	var own []string
	if p.PythonName != "" {
		target := "."
		var extras []string
		for _, e := range p.PythonExtras {
			if slices.Contains([]string{"dev", "test", "tests", "testing"}, e) {
				extras = append(extras, e)
			}
		}
		if len(extras) > 0 {
			target += "[" + strings.Join(extras, ",") + "]"
		}
		own = append(own, "-e", target)
	}
	own = append(own, p.PythonDevDeps...)
	for _, f := range []string{"requirements.txt", "requirements-dev.txt", "requirements-test.txt", "requirements_dev.txt", "requirements-tests.txt"} {
		if _, err := os.Stat(filepath.Join(b.dir, f)); err == nil {
			own = append(own, "-r", f)
		}
	}
	deps := pythonClosure(p, ups)
	if err := b.pipInstall(py, b.dir, own, deps); err != nil {
		return err
	}
	for _, u := range ups {
		if name := manifest.Read(u.Dir).PythonName; slices.Contains(deps, u) {
			b.env.ups[u.Repo].python = name
		}
	}
	if _, err := os.Stat(filepath.Join(venvBin(venv), "pytest")); err != nil && runtime.GOOS != "windows" {
		// Common test runner that projects often forget to declare. Optional.
		_, _ = b.run("install pytest", b.dir, b.env.Vars, py, "-m", "pip", "install", "-q", "pytest")
	}
	return b.ctx.Err()
}

// pipInstall installs own requirements together with candidate folders. Giving
// pip everything at once lets a candidate satisfy a requirement that no released
// version can. If a pin forbids that, the candidates are forced in afterwards.
func (b *builder) pipInstall(py, dir string, own []string, deps []*Upstream) error {
	pip := []string{py, "-m", "pip", "install", "-q", "--disable-pip-version-check"}
	var dirs []string
	for _, u := range deps {
		dirs = append(dirs, u.Dir)
	}
	if len(own)+len(dirs) == 0 {
		return nil
	}
	_, err := b.run("install Python dependencies", dir, b.env.Vars, slices.Concat(pip, dirs, own)...)
	if err == nil || len(dirs) == 0 || b.ctx.Err() != nil {
		return err
	}
	if len(own) > 0 {
		if _, err := b.run("install Python dependencies", dir, b.env.Vars, slices.Concat(pip, own)...); err != nil {
			return err
		}
	}
	if _, err := b.run("install candidate packages", dir, b.env.Vars, slices.Concat(pip, []string{"--force-reinstall", "--no-deps"}, dirs)...); err != nil {
		return err
	}
	if _, err := b.run("pip check", dir, b.env.Vars, py, "-m", "pip", "check"); err != nil {
		if b.ctx.Err() != nil {
			return b.ctx.Err()
		}
		b.env.Notes = append(b.env.Notes, "The candidate does not satisfy the declared version requirements: "+proc.Tail(err.Error(), 500))
	}
	return nil
}

// pythonClosure returns the candidates p needs, directly or through another candidate.
func pythonClosure(p *manifest.Project, ups []*Upstream) []*Upstream {
	return closure(p, ups, func(m *manifest.Project) string { return m.PythonName })
}

func closure(p *manifest.Project, ups []*Upstream, name func(*manifest.Project) string) []*Upstream {
	var out []*Upstream
	seen := map[string]bool{}
	var visit func(p *manifest.Project, list []*Upstream)
	visit = func(p *manifest.Project, list []*Upstream) {
		for _, u := range list {
			m := manifest.Read(u.Dir)
			if seen[u.Repo] || !p.DependsOn(name(m)) {
				continue
			}
			seen[u.Repo] = true
			out = append(out, u)
			visit(m, slices.Concat(u.Ups, ups))
		}
	}
	visit(p, ups)
	return out
}

// JavaScript.

func (b *builder) npmInstall(dir string) error {
	args := []string{"npm", "install", "--no-audit", "--no-fund"}
	if _, err := os.Stat(filepath.Join(dir, "package-lock.json")); err == nil {
		args = []string{"npm", "ci", "--no-audit", "--no-fund"}
	} else {
		args = append(args, "--no-package-lock")
	}
	_, err := b.run("install JavaScript dependencies", dir, b.env.Vars, args...)
	return err
}

func (b *builder) node(p *manifest.Project, ups []*Upstream) error {
	for _, lock := range []string{"pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"} {
		if _, err := os.Stat(filepath.Join(b.dir, lock)); err == nil {
			return &SetupError{Step: "install JavaScript dependencies", Output: "only npm is supported, but this repository has " + lock}
		}
	}
	deps, err := b.nodeDeps(b.dir, p, ups)
	if err != nil {
		return err
	}
	for _, u := range deps {
		if s := b.env.ups[u.Repo]; s != nil {
			s.node, s.tgz = manifest.Read(u.Dir).NodeName, b.packed[u.Dir]
		}
	}
	b.prependPath(filepath.Join(b.dir, "node_modules", ".bin"))
	return nil
}

// nodeDeps installs dir's dependencies, taking candidates from ups where dir
// needs them. It returns the candidates it used.
func (b *builder) nodeDeps(dir string, p *manifest.Project, ups []*Upstream) ([]*Upstream, error) {
	deps := closure(p, ups, func(m *manifest.Project) string { return m.NodeName })
	installErr := b.npmInstall(dir)
	if len(deps) == 0 || b.ctx.Err() != nil {
		return nil, installErr
	}
	// Installing the candidates also covers a first install that failed because
	// the new version is not published yet.
	args := []string{"npm", "install", "--no-save", "--no-audit", "--no-fund"}
	for _, u := range deps {
		tgz, err := b.pack(u)
		if err != nil {
			return nil, err
		}
		args = append(args, tgz)
	}
	_, err := b.run("install candidate packages", dir, b.env.Vars, args...)
	return deps, err
}

// buildNode installs and builds an upstream in its disposable folder, once.
func (b *builder) buildNode(u *Upstream) error {
	if b.built[u.Dir] {
		return nil
	}
	b.built[u.Dir] = true
	p := manifest.Read(u.Dir)
	if _, err := b.nodeDeps(u.Dir, p, u.Ups); err != nil {
		return err
	}
	if p.NodeScripts["build"] != "" {
		_, err := b.run("build "+u.Repo, u.Dir, b.env.Vars, "npm", "run", "build")
		return err
	}
	return nil
}

func (b *builder) pack(u *Upstream) (string, error) {
	if tgz := b.packed[u.Dir]; tgz != "" {
		return tgz, nil
	}
	if err := b.buildNode(u); err != nil {
		return "", err
	}
	dest := filepath.Join(b.tools, "pack-"+safe(u.Repo))
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	if _, err := b.run("npm pack "+u.Repo, u.Dir, b.env.Vars, "npm", "pack", "--pack-destination", dest); err != nil {
		return "", err
	}
	files, _ := filepath.Glob(filepath.Join(dest, "*.tgz"))
	if len(files) != 1 {
		return "", &SetupError{Step: "npm pack " + u.Repo, Output: "no tarball was produced"}
	}
	b.packed[u.Dir] = files[0]
	return files[0], nil
}

// Command-line tools.

// commands puts a logging wrapper on PATH for every executable u provides.
func (b *builder) commands(u *Upstream) error {
	p := manifest.Read(u.Dir)
	real := map[string][]string{}
	if len(p.PythonCLIs) > 0 && b.env.ups[u.Repo].python != "" {
		for _, c := range p.PythonCLIs {
			real[c] = []string{filepath.Join(venvBin(filepath.Join(b.tools, "venv")), c)}
		}
	} else if len(p.PythonCLIs) > 0 {
		venv := filepath.Join(b.tools, "cli-"+safe(u.Repo))
		py, err := b.venv(venv)
		if err != nil {
			return err
		}
		if err := b.pipInstall(py, b.tools, nil, append([]*Upstream{u}, pythonClosure(p, u.Ups)...)); err != nil {
			return err
		}
		for _, c := range p.PythonCLIs {
			real[c] = []string{filepath.Join(venvBin(venv), c)}
		}
	}
	if len(p.NodeBins) > 0 {
		if err := b.buildNode(u); err != nil {
			return err
		}
		for c, script := range p.NodeBins {
			real[c] = []string{"node", filepath.Join(u.Dir, filepath.FromSlash(script))}
		}
	}
	if p.GoModule != "" {
		r, err := b.run("list Go packages", u.Dir, b.env.Vars, "go", "list", "-f", "{{.Name}}", "./...")
		if err != nil {
			return err
		}
		if slices.Contains(strings.Fields(r.Stdout), "main") {
			out := filepath.Join(b.tools, "go-"+safe(u.Repo))
			if err := os.MkdirAll(out, 0o755); err != nil {
				return err
			}
			if _, err := b.run("build "+u.Repo, u.Dir, b.env.Vars, "go", "build", "-o", out+string(filepath.Separator), "./..."); err != nil {
				return err
			}
			entries, _ := os.ReadDir(out)
			for _, e := range entries {
				real[strings.TrimSuffix(e.Name(), ".exe")] = []string{filepath.Join(out, e.Name())}
			}
		}
	}
	if len(real) == 0 {
		return nil
	}
	calls := filepath.Join(b.tools, "calls-"+safe(u.Repo)+".log")
	b.env.ups[u.Repo].calls = calls
	for name, target := range real {
		if err := writeWrapper(filepath.Join(b.tools, "wrap"), name, calls, target); err != nil {
			return err
		}
	}
	return nil
}

func writeWrapper(dir, name, calls string, target []string) error {
	if name != filepath.Base(name) {
		return fmt.Errorf("invalid command name %q", name)
	}
	if runtime.GOOS == "windows" {
		quoted := `"` + strings.Join(target, `" "`) + `"`
		text := fmt.Sprintf("@echo off\r\necho %s>>\"%s\"\r\n%s %%*\r\n", name, calls, quoted)
		return os.WriteFile(filepath.Join(dir, name+".cmd"), []byte(text), 0o755)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	var parts []string
	for _, t := range target {
		parts = append(parts, quote(t))
	}
	text := fmt.Sprintf("#!/bin/sh\necho %s >> %s\nexec %s \"$@\"\n", quote(name), quote(calls), strings.Join(parts, " "))
	return os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755)
}

func safe(repo string) string { return strings.NewReplacer("/", "-", `\`, "-").Replace(repo) }

// Proof.

// Reset forgets earlier CLI calls. Call it before each check.
func (e *Env) Reset() {
	for _, s := range e.ups {
		if s.calls != "" {
			_ = os.Remove(s.calls) // it may not exist yet
		}
	}
}

// Proven reports whether the check that just ran used the candidate of repo.
func (e *Env) Proven(ctx context.Context, dir, repo string) (bool, string) {
	s := e.ups[repo]
	if s == nil {
		return false, "no candidate was prepared"
	}
	why := "no supported way to substitute this dependency"
	if s.python != "" {
		if ok, reason := e.provePython(ctx, dir, s); ok {
			return true, reason
		} else {
			why = reason
		}
	}
	if s.node != "" {
		if ok, reason := proveNode(dir, s); ok {
			return true, reason
		} else {
			why = reason
		}
	}
	if s.calls != "" {
		if b, err := os.ReadFile(s.calls); err == nil && len(b) > 0 {
			return true, fmt.Sprintf("the candidate command ran %d times", strings.Count(string(b), "\n"))
		}
		if s.python == "" && s.node == "" {
			why = "the test never called the candidate command"
		}
	}
	return false, why
}

func (e *Env) provePython(ctx context.Context, dir string, s *substitution) (bool, string) {
	const script = "import sys, importlib.metadata as m; print(m.distribution(sys.argv[1]).read_text('direct_url.json') or '')"
	r, err := proc.Run(ctx, proc.Cmd{Dir: dir, Env: e.Vars, Timeout: time.Minute, Args: []string{"python", "-c", script, s.python}})
	if err != nil || !r.OK() {
		return false, s.python + " is not installed in the test environment"
	}
	var meta struct {
		URL string `json:"url"`
	}
	if json.Unmarshal([]byte(r.Stdout), &meta) != nil || meta.URL == "" {
		return false, s.python + " was installed from a package index, not from the candidate"
	}
	u, err := url.Parse(meta.URL)
	if err != nil {
		return false, "unreadable package metadata"
	}
	p := u.Path
	if runtime.GOOS == "windows" {
		p = strings.TrimPrefix(p, "/")
	}
	got, err1 := os.Stat(filepath.FromSlash(p))
	want, err2 := os.Stat(s.dir)
	if err1 != nil || err2 != nil || !os.SameFile(got, want) {
		return false, s.python + " was installed from " + meta.URL
	}
	return true, "package metadata points to the candidate"
}

func proveNode(dir string, s *substitution) (bool, string) {
	b, err := os.ReadFile(filepath.Join(dir, "node_modules", ".package-lock.json"))
	if err != nil {
		return false, "node_modules has no install record"
	}
	var lock struct {
		Packages map[string]struct {
			Resolved string `json:"resolved"`
		} `json:"packages"`
	}
	if json.Unmarshal(b, &lock) != nil {
		return false, "node_modules has an unreadable install record"
	}
	found := false
	for path, p := range lock.Packages {
		if path != "node_modules/"+s.node && !strings.HasSuffix(path, "/node_modules/"+s.node) {
			continue
		}
		if !strings.HasPrefix(p.Resolved, "file:") || !strings.HasSuffix(filepath.ToSlash(p.Resolved), filepath.Base(filepath.Dir(s.tgz))+"/"+filepath.Base(s.tgz)) {
			return false, path + " still comes from " + p.Resolved
		}
		found = true
	}
	if !found {
		return false, s.node + " is not installed"
	}
	return true, "every installed copy comes from the candidate tarball"
}
