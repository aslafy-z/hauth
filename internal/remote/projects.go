package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Project is something an agent can work on: a repository on this host, or
// one on GitHub that would be cloned.
type Project struct {
	Name    string    `json:"name"`
	Dir     string    `json:"dir,omitempty"`  // absolute folder on this host
	Repo    string    `json:"repo,omitempty"` // address to clone
	Private bool      `json:"private,omitempty"`
	Updated time.Time `json:"updated,omitzero"`
}

// How far and how many repositories Folders looks for.
const (
	projectDepth = 3
	projectLimit = 200
)

// ErrNoGitHub means there is no GitHub login on this host to list with.
var ErrNoGitHub = errors.New("not signed in to GitHub on this host")

// Folders lists the git repositories a few levels below the home directory
// and the plain folders of ~/projects, last used first.
func (m *Manager) Folders() []Project {
	var out []Project
	_ = filepath.WalkDir(m.cfg.Home, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() || path == m.cfg.Home {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" {
			return fs.SkipDir
		}
		rel, _ := filepath.Rel(m.cfg.Home, path)
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			out = append(out, Project{Name: rel, Dir: path, Updated: lastUsed(path)})
			if len(out) >= projectLimit {
				return fs.SkipAll
			}
			return fs.SkipDir
		}
		if filepath.Dir(rel) == "projects" && !hasRepository(path) {
			out = append(out, Project{Name: rel, Dir: path, Updated: lastUsed(path)})
			return fs.SkipDir
		}
		if strings.Count(rel, string(filepath.Separator)) >= projectDepth-1 {
			return fs.SkipDir
		}
		return nil
	})
	slices.SortStableFunc(out, func(a, b Project) int { return b.Updated.Compare(a.Updated) })
	return out
}

// hasRepository reports whether a folder groups repositories.
func hasRepository(dir string) bool {
	found, _ := filepath.Glob(filepath.Join(dir, "*", ".git"))
	return len(found) > 0
}

// lastUsed is when git last wrote its index or changed branch, or when a
// plain folder last changed.
func lastUsed(dir string) time.Time {
	var last time.Time
	for _, f := range []string{".git", ".git/index", ".git/HEAD"} {
		if info, err := os.Lstat(filepath.Join(dir, f)); err == nil && info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	if info, err := os.Lstat(dir); err == nil && last.IsZero() {
		last = info.ModTime()
	}
	return last
}

// GitHub lists the repositories of this host's GitHub login, last pushed
// first, leaving out those already in folders.
func (m *Manager) GitHub(ctx context.Context, folders []Project) ([]Project, error) {
	gh, err := m.lookPath("gh")
	if err != nil {
		return nil, ErrNoGitHub
	}
	if _, _, code, err := m.cfg.Runner(ctx, gh, "auth", "token", "--hostname", "github.com"); err != nil || code != 0 {
		return nil, ErrNoGitHub
	}
	out, stderr, code, err := m.cfg.Runner(ctx, gh, "api",
		"user/repos?sort=pushed&per_page=100&affiliation=owner,collaborator,organization_member")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("GitHub: %s", strings.TrimSpace(stderr))
	}
	var repos []struct {
		FullName string    `json:"full_name"`
		CloneURL string    `json:"clone_url"`
		Private  bool      `json:"private"`
		Archived bool      `json:"archived"`
		PushedAt time.Time `json:"pushed_at"`
	}
	if err := json.Unmarshal([]byte(out), &repos); err != nil {
		return nil, fmt.Errorf("unexpected answer from GitHub: %w", err)
	}
	here := map[string]bool{}
	for _, f := range folders {
		here[originOf(f.Dir)] = true
	}
	var list []Project
	for _, r := range repos {
		if !r.Archived && !here[repoKey(r.CloneURL)] {
			list = append(list, Project{Name: r.FullName, Repo: r.CloneURL, Private: r.Private, Updated: r.PushedAt})
		}
	}
	return list, nil
}

// repoKey reduces the ways to write a repository's address to one.
func repoKey(address string) string {
	s := strings.TrimSpace(address)
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	} else {
		s = strings.Replace(s, ":", "/", 1) // git@host:owner/name
	}
	if _, rest, ok := strings.Cut(s, "@"); ok {
		s = rest
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git"))
}

// originOf reads where a repository was cloned from. It reads the file rather
// than run git, which would obey whatever configuration an agent left there.
func originOf(dir string) string {
	path := filepath.Join(dir, ".git", "config")
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return ""
	}
	in := false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			in = line == `[remote "origin"]`
			continue
		}
		if k, v, ok := strings.Cut(line, "="); in && ok && strings.TrimSpace(k) == "url" {
			return repoKey(v)
		}
	}
	return ""
}

// cloneDir returns the folder of a repository: the one it already has below
// ~/projects, or a new one there.
func (m *Manager) cloneDir(repo, dir string) (string, error) {
	name, err := repoName(repo)
	if err != nil {
		return "", err
	}
	if dir != "" {
		return dir, nil
	}
	u, err := parseRepo(repo)
	if err != nil {
		return "", err
	}
	names := []string{name}
	if owner := filepath.Base(filepath.Dir(u.Path)); owner != "/" && owner != "." && !strings.HasPrefix(owner, ".") {
		names = append(names, owner+"-"+name)
	}
	for _, n := range names {
		dir := filepath.Join(m.cfg.Home, "projects", n)
		entries, err := os.ReadDir(dir)
		if err == nil && len(entries) > 0 && originOf(dir) != repoKey(repo) {
			continue // another project has that name
		}
		return dir, nil
	}
	return "", fmt.Errorf("~/projects already has other folders named %s", strings.Join(names, " and "))
}

// needsClone reports whether the project folder still has to be filled.
func (s Spec) needsClone() bool {
	if s.Repo == "" {
		return false
	}
	_, err := os.Lstat(filepath.Join(s.Dir, ".git"))
	return err != nil
}

// checkFree refuses to clone over someone's files.
func checkFree(s Spec) error {
	if entries, err := os.ReadDir(s.Dir); err == nil && len(entries) > 0 {
		return fmt.Errorf("%s is not empty and is not a clone of %s", s.Dir, s.Repo)
	}
	return nil
}

const stagingPrefix = ".hauth-clone-"

// clone downloads the repository next to its future folder and returns where.
// Never into the folder itself: a sandbox may hold it and could slip in a
// hook that git would run here. It also means that an interrupted download
// is never mistaken for a project. git's own output explains failures.
func (m *Manager) clone(ctx context.Context, s Spec, out io.Writer) (string, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", errors.New("cloning needs git on this host: sudo apt install git")
	}
	if err := checkFree(s); err != nil {
		return "", err
	}
	parent := filepath.Dir(s.Dir)
	if err := makeDir(parent); err != nil {
		return "", err
	}
	old, _ := filepath.Glob(filepath.Join(parent, stagingPrefix+"*"))
	for _, dir := range old {
		if info, err := os.Lstat(dir); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(dir)
		}
	}
	staging, err := os.MkdirTemp(parent, stagingPrefix)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(staging, 0o755); err != nil {
		return "", err
	}
	if err := m.gitClone(ctx, s, staging, out); err != nil {
		_ = os.RemoveAll(staging)
		return "", err
	}
	return staging, nil
}

// settle moves a finished clone to its place, which must be free or empty.
func settle(staging, dir string) error {
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is no longer empty: %w", dir, err)
	}
	return os.Rename(staging, dir)
}

func (m *Manager) gitClone(ctx context.Context, s Spec, dir string, out io.Writer) error {
	args := []string{"clone", "--", s.Repo, dir}
	if gh, err := m.lookPath("gh"); err == nil {
		// Private repositories, without changing the user's git settings.
		helper := "credential.https://github.com.helper="
		args = append([]string{"-c", helper, "-c", helper + "!'" + strings.ReplaceAll(gh, "'", `'\''`) + "' auth git-credential"}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if s.Parent != "" {
		// A repository can send the download of its large files to any
		// address, and an agent chose this one.
		cmd.Env = append(cmd.Env, "GIT_LFS_SKIP_SMUDGE=1")
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("could not clone %s (if it is private, sign in to GitHub first): %w", s.Repo, err)
	}
	return nil
}
