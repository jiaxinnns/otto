// Package gitops wraps the git and gh command lines. Only this package commits,
// pushes or opens pull requests.
package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jiaxinnns/otto/internal/proc"
)

const networkTimeout = 5 * time.Minute

// Git runs one git command in dir and returns its trimmed output.
func Git(ctx context.Context, dir string, args ...string) (string, error) {
	return command(ctx, dir, append([]string{"git"}, args...))
}

func command(ctx context.Context, dir string, args []string) (string, error) {
	env := proc.Setenv(os.Environ(), "GIT_TERMINAL_PROMPT", "0")
	env = proc.Setenv(env, "GH_PROMPT_DISABLED", "1")
	r, err := proc.Run(ctx, proc.Cmd{Dir: dir, Args: args, Env: env, Timeout: networkTimeout})
	if err != nil {
		return "", err
	}
	if !r.OK() {
		return "", fmt.Errorf("%s failed (exit %d): %s", strings.Join(args[:min(3, len(args))], " "), r.Code, proc.Tail(r.Output(), 2000))
	}
	return strings.TrimRight(r.Stdout, "\r\n"), nil
}

// Repo is a local clone that Otto creates worktrees from.
type Repo struct {
	Name          string // owner/name, or local/<folder> without a GitHub remote
	Dir           string
	HasRemote     bool
	DefaultBranch string // set by Prepare
	BaseSHA       string // set by Prepare
}

// Owner is the part of the name before the slash.
func (r *Repo) Owner() string { o, _, _ := strings.Cut(r.Name, "/"); return o }

// OnGitHub reports whether gh can be used with this repository.
func (r *Repo) OnGitHub() bool { return r.HasRemote && r.Owner() != "local" }

var remoteURL = regexp.MustCompile(`github\.com(?::\d+)?[:/]([^/]+)/([^/]+?)(?:\.git)?/?$`)

// Open identifies the repository that contains dir.
func Open(ctx context.Context, dir string) (*Repo, error) {
	top, err := Git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("%s is not a Git repository", dir)
	}
	r := &Repo{Dir: filepath.FromSlash(top), Name: "local/" + filepath.Base(top)}
	if raw, err := Git(ctx, dir, "config", "--get", "remote.origin.url"); err == nil {
		r.HasRemote = true
		expanded, _ := Git(ctx, dir, "remote", "get-url", "origin") // applies url.*.insteadOf
		for _, url := range []string{raw, expanded} {
			if m := remoteURL.FindStringSubmatch(url); m != nil {
				r.Name = m[1] + "/" + m[2]
				break
			}
		}
	}
	return r, nil
}

// Prepare fetches the remote default branch and records the commit to start from.
func (r *Repo) Prepare(ctx context.Context) error {
	if r.BaseSHA != "" {
		return nil
	}
	ref := "HEAD"
	if r.HasRemote {
		out, err := Git(ctx, r.Dir, "ls-remote", "--symref", "origin", "HEAD")
		if err != nil {
			return err
		}
		line, _, _ := strings.Cut(out, "\n")
		line = strings.TrimPrefix(line, "ref: refs/heads/")
		branch, _, ok := strings.Cut(line, "\t")
		if !ok || branch == "" {
			return fmt.Errorf("%s: the remote has no default branch yet; push a first commit", r.Name)
		}
		r.DefaultBranch = branch
		if _, err := Git(ctx, r.Dir, "fetch", "--quiet", "origin", branch); err != nil {
			return err
		}
		ref = "FETCH_HEAD"
	} else {
		r.DefaultBranch, _ = Git(ctx, r.Dir, "branch", "--show-current") // empty when detached
	}
	sha, err := Git(ctx, r.Dir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return fmt.Errorf("%s has no commits yet", r.Name)
	}
	r.BaseSHA = sha
	return nil
}

// Dirty reports uncommitted changes in the user's checkout.
func (r *Repo) Dirty(ctx context.Context) bool {
	out, err := Git(ctx, r.Dir, "status", "--porcelain")
	return err == nil && out != ""
}

// AddBranchWorktree creates path on a new branch starting at the base commit.
func (r *Repo) AddBranchWorktree(ctx context.Context, path, branch string) error {
	_, err := Git(ctx, r.Dir, "worktree", "add", "--quiet", "--no-track", "-b", branch, path, r.BaseSHA)
	return err
}

// Snapshot makes sure path is a detached worktree at sha, without leftovers
// from earlier use. Ignored files, such as installed dependencies, are kept.
func (r *Repo) Snapshot(ctx context.Context, path, sha string) error {
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		_, err := Git(ctx, r.Dir, "worktree", "add", "--quiet", "--detach", path, sha)
		return err
	}
	if _, err := Git(ctx, path, "checkout", "--quiet", "--force", "--detach", sha); err != nil {
		return err
	}
	_, err := Git(ctx, path, "clean", "-fdq", "-e", "node_modules")
	return err
}

// RemoveWorktree deletes a worktree and its registration.
func (r *Repo) RemoveWorktree(ctx context.Context, path string) error {
	_, err := Git(ctx, r.Dir, "worktree", "remove", "--force", path)
	return err
}

// Head returns the commit checked out in a worktree.
func Head(ctx context.Context, dir string) (string, error) {
	return Git(ctx, dir, "rev-parse", "HEAD")
}

// Discard drops every change in an Otto worktree and reports whether there was one.
func Discard(ctx context.Context, dir, branch, sha string) (bool, error) {
	changed, err := Changed(ctx, dir, branch, sha)
	if err != nil || !changed {
		return changed, err
	}
	if err := pin(ctx, dir, branch, sha); err != nil {
		return true, err
	}
	if _, err := Git(ctx, dir, "reset", "--quiet", "--hard", sha); err != nil {
		return true, err
	}
	_, err = Git(ctx, dir, "clean", "-fdq")
	return true, err
}

// Changed reports whether a worktree differs from the given branch and commit.
func Changed(ctx context.Context, dir, branch, sha string) (bool, error) {
	status, err := Git(ctx, dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	head, err := Head(ctx, dir)
	if err != nil {
		return false, err
	}
	current, _ := Git(ctx, dir, "branch", "--show-current")
	return status != "" || head != sha || current != branch, nil
}

// pin puts a worktree back on its branch at sha while keeping file contents, so
// commits or branch switches made by an agent become plain uncommitted changes.
func pin(ctx context.Context, dir, branch, sha string) error {
	if _, err := Git(ctx, dir, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
		return err
	}
	_, err := Git(ctx, dir, "reset", "--quiet", "--mixed", sha)
	return err
}

// ErrHook means the repository's own commit hooks rejected the commit.
type ErrHook struct{ Output string }

func (e *ErrHook) Error() string { return "commit rejected: " + e.Output }

// Installed dependencies and OS files are never committed, even when a
// repository forgets to ignore them.
var neverCommit = []string{
	"node_modules", ".venv", "venv", "__pycache__", ".pytest_cache", ".DS_Store",
}

// Commit records all changes in a worktree as one commit on branch, on top of
// parent. It returns parent unchanged if there is nothing to commit.
func Commit(ctx context.Context, dir, branch, parent, message string) (string, error) {
	if err := pin(ctx, dir, branch, parent); err != nil {
		return "", err
	}
	args := []string{"add", "--all", "--", "."}
	for _, p := range neverCommit {
		args = append(args, ":(exclude,glob)**/"+p, ":(exclude,glob)**/"+p+"/**")
	}
	if _, err := Git(ctx, dir, args...); err != nil {
		return "", err
	}
	staged, err := Git(ctx, dir, "diff", "--cached", "--name-only")
	if err != nil {
		return "", err
	}
	if staged == "" {
		return parent, nil
	}
	r, err := proc.Run(ctx, proc.Cmd{
		Dir: dir, Args: []string{"git", "commit", "--quiet", "-F", "-"},
		Env: proc.SafeEnv(), Stdin: message, Timeout: 10 * time.Minute,
	})
	if err != nil {
		return "", err
	}
	if !r.OK() {
		return "", &ErrHook{Output: proc.Tail(r.Output(), 4000)}
	}
	return Head(ctx, dir)
}

// FileChange is one file in a diff.
type FileChange struct {
	Path    string
	Added   int
	Removed int
}

// Changes lists the files that differ between two commits.
func Changes(ctx context.Context, dir, from, to string) ([]FileChange, error) {
	if from == to {
		return nil, nil
	}
	out, err := Git(ctx, dir, "diff", "--numstat", "--no-renames", "-z", from, to)
	if err != nil {
		return nil, err
	}
	var list []FileChange
	for _, line := range strings.Split(out, "\x00") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		added, _ := strconv.Atoi(parts[0]) // "-" for binary files counts as zero
		removed, _ := strconv.Atoi(parts[1])
		list = append(list, FileChange{Path: parts[2], Added: added, Removed: removed})
	}
	return list, nil
}

// Diff returns the patch between two commits.
func Diff(ctx context.Context, dir, from, to string) (string, error) {
	return Git(ctx, dir, "diff", "--no-color", "--no-ext-diff", from, to)
}

// Show returns a file's content at a commit, or "" if it does not exist there.
func Show(ctx context.Context, dir, sha, path string) string {
	out, err := Git(ctx, dir, "show", sha+":"+path)
	if err != nil {
		return ""
	}
	return out
}

// Match is one line found by Grep.
type Match struct {
	File string
	Line int
	Text string
}

// Grep finds fixed strings in the tracked files of a commit.
func Grep(ctx context.Context, dir, sha string, terms []string, pathspecs ...string) []Match {
	if len(terms) == 0 {
		return nil
	}
	args := []string{"grep", "-n", "-I", "-F", "--no-color"}
	for _, t := range terms {
		args = append(args, "-e", t)
	}
	args = append(append(args, sha, "--"), pathspecs...)
	out, err := Git(ctx, dir, args...)
	if err != nil {
		return nil // git grep exits 1 when nothing matches
	}
	var list []Match
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(strings.TrimPrefix(line, sha+":"), ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, _ := strconv.Atoi(parts[1])
		list = append(list, Match{File: parts[0], Line: n, Text: strings.TrimSpace(proc.Tail(parts[2], 300))})
	}
	return list
}

// Push publishes a branch.
func Push(ctx context.Context, dir, branch string) error {
	_, err := Git(ctx, dir, "push", "--quiet", "origin", "refs/heads/"+branch+":refs/heads/"+branch)
	return err
}

// GitHub commands.

// CheckGitHub verifies that gh is installed and logged in.
func CheckGitHub(ctx context.Context) error {
	if _, err := command(ctx, "", []string{"gh", "auth", "status", "--hostname", "github.com"}); err != nil {
		return fmt.Errorf("gh is missing or not logged in (run `gh auth login`): %w", err)
	}
	return nil
}

// CanWrite reports whether the user may push to a repository.
func CanWrite(ctx context.Context, name string) (bool, error) {
	out, err := command(ctx, "", []string{"gh", "repo", "view", name, "--json", "viewerPermission", "--jq", ".viewerPermission"})
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(out) {
	case "ADMIN", "MAINTAIN", "WRITE":
		return true, nil
	}
	return false, nil
}

// SearchCode returns the repositories of an owner whose code mentions term.
func SearchCode(ctx context.Context, owner, term string) ([]string, error) {
	// "--" keeps terms such as "--flag" from being read as options.
	out, err := command(ctx, "", []string{"gh", "search", "code", "--owner", owner, "--limit", "50", "--json", "repository", "--", `"` + term + `"`})
	if err != nil {
		return nil, err
	}
	var hits []struct {
		Repository struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
	}
	if err := json.Unmarshal([]byte(out), &hits); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var repos []string
	for _, h := range hits {
		if n := h.Repository.NameWithOwner; n != "" && !seen[n] {
			seen[n] = true
			repos = append(repos, n)
		}
	}
	return repos, nil
}

// Clone downloads a GitHub repository.
func Clone(ctx context.Context, name, dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	_, err := command(ctx, "", []string{"gh", "repo", "clone", name, dir, "--", "--quiet"})
	return err
}

// CreateDraftPR opens a draft pull request and returns its URL.
func CreateDraftPR(ctx context.Context, dir, repo, base, head, title, bodyFile string) (string, error) {
	out, err := command(ctx, dir, []string{"gh", "pr", "create", "--repo", repo, "--draft",
		"--base", base, "--head", head, "--title", title, "--body-file", bodyFile})
	if err != nil {
		return "", err
	}
	lines := strings.Fields(out)
	if len(lines) == 0 {
		return "", errors.New("gh did not print a pull request URL")
	}
	return lines[len(lines)-1], nil
}

// EditPR replaces the body of a pull request.
func EditPR(ctx context.Context, dir, url, bodyFile string) error {
	_, err := command(ctx, dir, []string{"gh", "pr", "edit", url, "--body-file", bodyFile})
	return err
}
