package remote

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/gh"
)

// Project is something an agent can work on: a repository on this host, or
// one of a site that would be cloned.
type Project struct {
	Name    string    `json:"name"`
	Dir     string    `json:"dir,omitempty"`  // absolute folder on this host
	Repo    string    `json:"repo,omitempty"` // address to clone
	Host    string    `json:"host,omitempty"` // site it comes from
	Private bool      `json:"private,omitempty"`
	Updated time.Time `json:"updated,omitzero"`
	// ReadOnly is set for a folder that agents could not work in.
	ReadOnly bool `json:"read_only,omitempty"`
}

// ReadOnly returns what to do about a folder that is there but not for this
// user to write in, as when it is mounted in a container and belongs to
// somebody else. It is empty for any other.
func ReadOnly(dir string) (fix string) { return whyReadOnly(dir, "chown -R") }

func whyReadOnly(dir, chown string) string {
	err := unix.Access(dir, unix.W_OK)
	if errors.Is(err, unix.EROFS) {
		return "mount it for writing"
	} else if !errors.Is(err, unix.EACCES) {
		return ""
	}
	// Quoted, or a space in the name would hand over another folder.
	quoted := "'" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
	var st unix.Stat_t
	if unix.Stat(dir, &st) == nil {
		switch keep := KeepID(); {
		case int(st.Uid) == os.Getuid():
			return "chmod u+w " + quoted
		case st.Uid == Unmapped && inContainer():
			// Even root is refused in here.
			return fmt.Sprintf("sudo %s %s <this folder>, on the machine it is mounted from", chown, OnMachine())
		case keep != "" && st.Uid == 0 && !onOwnMount(dir):
			return "run the container with " + keep + ", and :U at the end of the mount of a volume already used"
		}
	}
	return fmt.Sprintf("sudo %s %d:%d %s", chown, os.Getuid(), os.Getgid(), quoted)
}

// creating explains why nothing can be created in a folder. What is in it
// already can belong to others, so only the folder itself is to change hands.
func creating(dir string, err error) error {
	if fix := whyReadOnly(dir, "chown"); fix != "" {
		return fmt.Errorf("nothing can be created in %s. To allow it: %s", dir, fix)
	}
	return err
}

// How far and how many repositories Folders looks for.
const (
	projectDepth = 3
	projectLimit = 200
)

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
			out = append(out, Project{Name: rel, Dir: path, Updated: lastUsed(path), ReadOnly: ReadOnly(path) != ""})
			if len(out) >= projectLimit {
				return fs.SkipAll
			}
			return fs.SkipDir
		}
		if filepath.Dir(rel) == "projects" && !hasRepository(path) {
			out = append(out, Project{Name: rel, Dir: path, Updated: lastUsed(path), ReadOnly: ReadOnly(path) != ""})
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

// Online lists the repositories of the sites this host is signed in to, last
// changed first, leaving out those already in folders. Sites that do not
// answer are in the error; the others are listed all the same.
func (m *Manager) Online(ctx context.Context, folders []Project) ([]Project, error) {
	sites := m.Sites()
	lists, errs := make([][]Project, len(sites)), make([]error, len(sites))
	var wg sync.WaitGroup
	for _, c := range siteCLIs {
		wg.Go(func() {
			for i, s := range sites {
				if s.CLI != c.name {
					continue
				}
				if lists[i], errs[i] = m.projectsOn(ctx, s); errs[i] != nil {
					errs[i] = fmt.Errorf("%s: %w", s.Host, errs[i])
				}
			}
		})
	}
	wg.Wait()
	here := map[string]bool{}
	for _, f := range folders {
		here[originOf(f.Dir)] = true
	}
	all := slices.DeleteFunc(slices.Concat(lists...), func(p Project) bool { return here[repoKey(p.Repo)] })
	slices.SortStableFunc(all, func(a, b Project) int { return b.Updated.Compare(a.Updated) })
	return all, errors.Join(errs...)
}

func (m *Manager) projectsOn(ctx context.Context, s Site) ([]Project, error) {
	bin, err := m.lookPath(s.CLI)
	if err != nil {
		return nil, err
	}
	query := "user/repos?sort=pushed&per_page=100&affiliation=owner,collaborator,organization_member"
	if s.CLI == "glab" {
		query = "projects?membership=true&archived=false&simple=true&order_by=last_activity_at&per_page=100"
	}
	out, err := m.ask(ctx, s, bin, query)
	if err != nil {
		return nil, err
	}
	// Each of the two fills its own names.
	var repos []struct {
		FullName string    `json:"full_name"`
		CloneURL string    `json:"clone_url"`
		Private  bool      `json:"private"`
		Archived bool      `json:"archived"`
		PushedAt time.Time `json:"pushed_at"`

		Path         string    `json:"path_with_namespace"`
		HTTPURL      string    `json:"http_url_to_repo"`
		Visibility   string    `json:"visibility"`
		LastActivity time.Time `json:"last_activity_at"`
	}
	if err := json.Unmarshal([]byte(out), &repos); err != nil {
		return nil, fmt.Errorf("unexpected answer: %w", err)
	}
	var list []Project
	for _, r := range repos {
		p := Project{Name: r.FullName, Repo: r.CloneURL, Host: s.Host, Private: r.Private, Updated: r.PushedAt}
		if s.CLI == "glab" {
			p = Project{Name: r.Path, Repo: r.HTTPURL, Host: s.Host, Private: r.Visibility == "private", Updated: r.LastActivity}
		}
		if _, err := repoName(p.Repo); err == nil && !r.Archived {
			list = append(list, p)
		}
	}
	return list, nil
}

// ask reads one address of a site's API.
func (m *Manager) ask(ctx context.Context, s Site, bin, query string) (string, error) {
	unlock, err := common.LockCLI(ctx, m.cfg.Home, s.CLI)
	if err != nil {
		return "", errors.New("no answer")
	}
	defer unlock()
	if ctx.Err() != nil {
		return "", errors.New("no answer")
	}
	// Not stopped when the page that asked goes away: the CLI may be about to
	// write a token that works once.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), common.PerHost)
	defer cancel()
	argv := []string{bin, "api", "--hostname", s.Host, query}
	if s.CLI == "glab" {
		// Its --hostname takes no port.
		argv = []string{"env", "GITLAB_HOST=" + s.Host, bin, "api", query}
	}
	out, stderr, code, err := m.cfg.Runner(ctx, argv[0], argv[1:]...)
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", errors.New("no answer")
	}
	if code != 0 {
		return "", errors.New(cmp.Or(errorLine(stderr), "no answer"))
	}
	return out, nil
}

// errorLine is what a CLI said went wrong. glab puts a title above it.
func errorLine(stderr string) string {
	for line := range strings.Lines(stderr) {
		if line = strings.TrimSpace(line); line != "" && line != "ERROR" {
			return line
		}
	}
	return ""
}

var sshAddress = regexp.MustCompile(`^(?:ssh://)?git@([^:/\s]+)(?::\d+/|[:/])(\S+)$`)

// repoAddress is the address to clone in one of the ways people copy it: the
// link of any page of a repository, or its address for ssh. Anything else comes
// back as it is.
func repoAddress(s string) string {
	if m := sshAddress.FindStringSubmatch(s); m != nil {
		s = "https://" + m[1] + "/" + m[2]
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" {
		return s
	}
	path, _, _ := strings.Cut(u.Path, "/-/")
	if parts := strings.Split(path, "/"); strings.EqualFold(u.Host, gh.DefaultHost) && len(parts) > 3 {
		path = strings.Join(parts[:3], "/")
	}
	if path == u.Path && !strings.ContainsAny(s, "?#") {
		return s
	}
	return (&url.URL{Scheme: u.Scheme, User: u.User, Host: u.Host, Path: path}).String()
}

// IsAddress reports whether s is the address of a repository, not a folder.
func IsAddress(s string) bool { return strings.Contains(repoAddress(s), "://") }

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
	data, err := readSmall(path)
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
	if owners := strings.Trim(filepath.Dir(u.Path), "/"); owners != "" && owners != "." && !strings.HasPrefix(owners, ".") {
		// Groups of GitLab have groups in them.
		full := strings.ReplaceAll(owners, "/", "-") + "-" + name
		names = append(names, filepath.Base(owners)+"-"+name, full, strings.ReplaceAll(u.Host, ":", "-")+"-"+full)
	}
	for _, n := range names {
		dir := filepath.Join(m.cfg.Home, "projects", n)
		entries, err := os.ReadDir(dir)
		if err == nil && len(entries) > 0 && originOf(dir) != repoKey(repo) {
			continue // another project has that name
		}
		return dir, nil
	}
	return "", fmt.Errorf("~/projects already has other folders named %s", strings.Join(slices.Compact(names), ", "))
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
		return "", creating(parent, err)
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

// noLogin is git without an account of the site, or with one that it refuses.
// With a good one, sites do not tell a private repository from a missing one.
var (
	noLogin  = regexp.MustCompile(`could not read (Username|Password)|Authentication failed|error: 401`)
	noAccess = regexp.MustCompile(noLogin.String() + `|' not found|error: 403`)
)

func (m *Manager) gitClone(ctx context.Context, s Spec, dir string, out io.Writer) error {
	u, err := parseRepo(s.Repo)
	if err != nil {
		return err
	}
	args := []string{"clone", "--", s.Repo, dir}
	if f, ok := out.(*os.File); ok {
		// git only sees a pipe.
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			args = slices.Insert(args, 1, "--progress")
		}
	}
	known := false
	for _, site := range m.Sites() {
		bin, err := m.lookPath(site.CLI)
		if err != nil || !strings.EqualFold(site.Host, u.Host) {
			continue
		}
		known = true
		// A token about to end is renewed here, under the lock, rather than by
		// the helper. When this fails, git says what is wrong.
		_, _ = m.ask(ctx, site, bin, "user")
		// Private repositories, without changing the user's git settings.
		helper := "credential.https://" + u.Host + ".helper="
		args = append([]string{"-c", helper, "-c", helper + "!'" + strings.ReplaceAll(bin, "'", `'\''`) + "' auth git-credential"}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if s.Parent != "" {
		// A repository can send the download of its large files to any
		// address, and an agent chose this one.
		cmd.Env = append(cmd.Env, "GIT_LFS_SKIP_SMUDGE=1")
	}
	var said strings.Builder
	w := io.MultiWriter(out, &said)
	cmd.Stdout, cmd.Stderr = w, w
	if err = cmd.Run(); err == nil {
		return nil
	}
	if !noAccess.MatchString(said.String()) {
		if _, fatal, ok := strings.Cut(said.String(), "fatal: "); ok {
			fatal, _, _ = strings.Cut(fatal, "\n")
			err = errors.New(strings.TrimSpace(fatal))
		}
		return fmt.Errorf("could not clone %s: %w", s.Repo, err)
	}
	// The page reads "sign in to" in these, and offers it.
	if known && noLogin.MatchString(said.String()) {
		return fmt.Errorf("could not clone %s: sign in to %s again", s.Repo, u.Host)
	}
	if known {
		return fmt.Errorf("could not clone %s: check the link, and what your account on %s can open", s.Repo, u.Host)
	}
	return fmt.Errorf("could not clone %s: check the link, or sign in to %s if it is private", s.Repo, u.Host)
}
