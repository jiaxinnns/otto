// Package manifest reads package names, commands and dependencies from project
// files. It is shared by the risk rules, impact search and candidate testing.
package manifest

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Project describes what one repository's root manifests declare.
type Project struct {
	PythonName   string
	PythonExtras []string // names of optional dependency groups
	PythonCLIs   []string
	// PythonDevDeps are requirements from dependency groups named dev or test.
	PythonDevDeps []string
	IsPython      bool

	NodeName    string
	NodeScripts map[string]string
	NodeBins    map[string]string // command name to script path
	IsNode      bool

	GoModule string

	deps map[string]bool
}

// Read loads the manifests in dir. Missing or broken files are ignored.
func Read(dir string) *Project {
	p := &Project{deps: map[string]bool{}}
	read := func(name string) (string, bool) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		return string(b), err == nil
	}
	if text, ok := read("pyproject.toml"); ok {
		var t pyproject
		if _, err := toml.Decode(text, &t); err == nil {
			p.IsPython = t.Project.Name != "" || t.Tool.Poetry.Name != "" || len(t.BuildSystem) > 0
			p.PythonName = first(t.Project.Name, t.Tool.Poetry.Name)
			for k := range t.Project.Optional {
				p.PythonExtras = append(p.PythonExtras, k)
			}
			for _, g := range []string{"dev", "test", "tests"} {
				for _, item := range t.Groups[g] {
					if s, ok := item.(string); ok {
						p.PythonDevDeps = append(p.PythonDevDeps, s)
					}
				}
			}
			for k := range t.Project.Scripts {
				p.PythonCLIs = append(p.PythonCLIs, k)
			}
			for k := range t.Tool.Poetry.Scripts {
				p.PythonCLIs = append(p.PythonCLIs, k)
			}
		}
	}
	for _, f := range []string{"setup.py", "setup.cfg", "requirements.txt"} {
		text, ok := read(f)
		p.IsPython = p.IsPython || ok
		if m := setupName.FindStringSubmatch(text); m != nil && f != "requirements.txt" && p.PythonName == "" {
			p.PythonName = m[1]
		}
	}
	if text, ok := read("package.json"); ok {
		var n packageJSON
		if json.Unmarshal([]byte(text), &n) == nil {
			p.IsNode, p.NodeName, p.NodeScripts, p.NodeBins = true, n.Name, n.Scripts, map[string]string{}
			var single string
			if json.Unmarshal(n.Bin, &single) == nil && single != "" {
				p.NodeBins[path.Base(n.Name)] = single
			} else {
				_ = json.Unmarshal(n.Bin, &p.NodeBins) // absent or malformed: no commands
			}
		}
	}
	if text, ok := read("go.mod"); ok {
		if m := goModule.FindStringSubmatch(text); m != nil {
			p.GoModule = m[1]
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if IsManifest(e.Name()) {
			if text, ok := read(e.Name()); ok {
				for d := range Dependencies(e.Name(), text) {
					p.deps[d] = true
				}
			}
		}
	}
	sort.Strings(p.PythonExtras)
	sort.Strings(p.PythonCLIs)
	return p
}

// DependsOn reports whether a root manifest names the given package.
func (p *Project) DependsOn(name string) bool {
	return name != "" && p.deps[normalise(name)]
}

// Names returns the package names other repositories would use for this one.
func (p *Project) Names() []string {
	var out []string
	for _, n := range []string{p.PythonName, p.NodeName, p.GoModule} {
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

type pyproject struct {
	BuildSystem map[string]any `toml:"build-system"`
	Project     struct {
		Name         string              `toml:"name"`
		Dependencies []string            `toml:"dependencies"`
		Optional     map[string][]string `toml:"optional-dependencies"`
		Scripts      map[string]string   `toml:"scripts"`
	} `toml:"project"`
	Groups map[string][]any `toml:"dependency-groups"`
	Tool   struct {
		Poetry struct {
			Name         string         `toml:"name"`
			Dependencies map[string]any `toml:"dependencies"`
			Scripts      map[string]any `toml:"scripts"`
		} `toml:"poetry"`
	} `toml:"tool"`
}

type packageJSON struct {
	Name     string            `json:"name"`
	Scripts  map[string]string `json:"scripts"`
	Bin      json.RawMessage   `json:"bin"`
	Deps     map[string]string `json:"dependencies"`
	Dev      map[string]string `json:"devDependencies"`
	Peer     map[string]string `json:"peerDependencies"`
	Optional map[string]string `json:"optionalDependencies"`
}

var (
	setupName    = regexp.MustCompile(`(?m)\bname\s*=\s*['"]?([A-Za-z0-9._-]+)`)
	goModule     = regexp.MustCompile(`(?m)^module\s+(\S+)`)
	goRequire    = regexp.MustCompile(`(?m)^\s*(?:require\s+)?([\w.-]+\.[\w-]+/\S+)\s+v\d`)
	requirement  = regexp.MustCompile(`^\s*([A-Za-z0-9][A-Za-z0-9._-]*)`)
	requirements = regexp.MustCompile(`^requirements.*\.(txt|in)$`)
	separators   = regexp.MustCompile(`[-_.]+`)
	cargoSection = regexp.MustCompile(`^\[(.*dependencies)\]`)
)

// IsManifest reports whether a file declares dependencies.
func IsManifest(file string) bool {
	switch path.Base(file) {
	case "pyproject.toml", "package.json", "go.mod", "Cargo.toml":
		return true
	}
	return requirements.MatchString(path.Base(file))
}

// Dependencies returns the normalised package names declared in a manifest.
func Dependencies(file, text string) map[string]bool {
	out := map[string]bool{}
	python := func(list []string) {
		for _, d := range list {
			if m := requirement.FindStringSubmatch(d); m != nil {
				out[normalise(m[1])] = true
			}
		}
	}
	switch base := path.Base(file); {
	case base == "pyproject.toml":
		var t pyproject
		if _, err := toml.Decode(text, &t); err != nil {
			return out
		}
		python(t.Project.Dependencies)
		for _, list := range t.Project.Optional {
			python(list)
		}
		for _, list := range t.Groups {
			for _, item := range list {
				if s, ok := item.(string); ok {
					python([]string{s})
				}
			}
		}
		for d := range t.Tool.Poetry.Dependencies {
			if d != "python" {
				out[normalise(d)] = true
			}
		}
	case base == "package.json":
		var n packageJSON
		if json.Unmarshal([]byte(text), &n) != nil {
			return out
		}
		for _, m := range []map[string]string{n.Deps, n.Dev, n.Peer, n.Optional} {
			for d := range m {
				out[normalise(d)] = true
			}
		}
	case base == "go.mod":
		for _, m := range goRequire.FindAllStringSubmatch(text, -1) {
			out[normalise(m[1])] = true
		}
	case base == "Cargo.toml":
		in := false
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				in = cargoSection.MatchString(line)
			} else if name, _, ok := strings.Cut(line, "="); in && ok && !strings.HasPrefix(line, "#") {
				out[normalise(strings.TrimSpace(name))] = true
			}
		}
	case requirements.MatchString(base):
		python(strings.Split(text, "\n"))
	}
	return out
}

// normalise follows Python's rule that -, _ and . are the same, and ignores case.
// Applying it to every ecosystem is harmless because names stay unique in practice.
func normalise(name string) string {
	return strings.ToLower(separators.ReplaceAllString(name, "-"))
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// NodeScripts returns the scripts defined in the text of a package.json file.
func NodeScripts(text string) map[string]string {
	var n packageJSON
	if json.Unmarshal([]byte(text), &n) != nil {
		return nil
	}
	return n.Scripts
}
