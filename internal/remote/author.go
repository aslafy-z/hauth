package remote

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
)

// hauth tells git who makes commits through settings of its own, which git
// reads in the place of those of the system: whatever the user sets wins,
// wherever they set it, and hauth never writes in their files.
//
// Below a home directory, authorDir has "config", which git reads and which
// includes "names" and the settings of the system. "names" chooses among the
// files that have the name of an account, one for each site: in a repository
// of a site, the account there, and elsewhere the first account.
const (
	authorDir = ".config/git/hauth"
	gitSystem = "GIT_CONFIG_SYSTEM"

	// nobody is for the repositories of a site that did not tell the name yet:
	// git refuses to commit with an empty one.
	nobody = "nobody"

	// authorAge is when a site is asked again: an address can turn private.
	authorAge = 24 * time.Hour
)

func authorConfig(home string) string {
	return filepath.Join(home, filepath.FromSlash(authorDir), "config")
}

// UseAuthors has the programs that this one starts make commits as the
// accounts signed in to. Someone who chose the system's settings of git keeps
// their choice.
func UseAuthors(home string) error {
	path := authorConfig(home)
	if at := os.Getenv(gitSystem); at != "" && !strings.HasSuffix(at, "/"+authorDir+"/config") {
		return nil
	}
	if err := includeNames(path); err != nil {
		return err
	}
	return os.Setenv(gitSystem, path)
}

// includeNames writes the file that git reads. What `git config --system` has
// added to it since stays.
func includeNames(path string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	text := string(data)
	// The settings of the system come last, and win.
	for _, file := range []string{"names", systemSettings(context.Background())} {
		if include := "[include]\n\tpath = " + gitQuote(file) + "\n"; !strings.Contains(text, include) {
			text += include
		}
	}
	if text == string(data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return common.WriteFile(path, []byte(text), 0o600)
}

// SetAuthors writes who makes commits, when the accounts or the user's own
// settings changed, and reports whether it did. It asks each site for the name
// of the account. One that does not answer is asked again by later calls, less
// and less often.
func (m *Manager) SetAuthors(ctx context.Context) (bool, error) {
	if _, due := m.authorsDue(); !due {
		return false, nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		return false, nil
	}
	if err := includeNames(authorConfig(m.cfg.Home)); err != nil {
		return false, err
	}
	dir := filepath.Dir(authorConfig(m.cfg.Home))
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	unlock, err := common.LockFile(lctx, m.cfg.Home, "authors.lock")
	if err != nil {
		return false, err
	}
	defer unlock()
	tries, due := m.authorsDue()
	if !due {
		return false, nil
	}

	state := m.authorState() // before the rest: what changes meanwhile is for the next call
	var sites []Site
	if len(m.OwnAuthor(ctx)) == 0 {
		sites = slices.DeleteFunc(m.Sites(), func(s Site) bool {
			clean, err := adapter.CleanHost(s.Host)
			return err != nil || clean != s.Host
		})
	}
	var errs []error
	write := func(name, text string) {
		errs = append(errs, common.WriteFile(filepath.Join(dir, name), []byte(text), 0o600))
	}
	files := map[string]string{} // site -> what has its name
	var keep []string
	unanswered := false
	for _, s := range sites {
		file := s.Host + ".gitconfig"
		if err := m.askAuthor(ctx, s, filepath.Join(dir, file)); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.Host, err))
			file, unanswered = nobody, true
		}
		files[s.Host] = file
		keep = append(keep, file)
	}

	var b strings.Builder
	bySite := choosesBySite(gitOutput(ctx, m.cfg.Home, "", "version"))
	if first := slices.IndexFunc(sites, func(s Site) bool { return files[s.Host] != nobody }); first >= 0 && (bySite || len(sites) == 1) {
		fmt.Fprintf(&b, "[include]\n\tpath = %s\n", files[sites[first].Host])
	}
	if unanswered {
		write(nobody, "[user]\n\tname = \"\"\n\temail = \"\"\n")
	}
	if bySite {
		// The last one counts for git: with remotes on two sites, the first
		// account signs, as elsewhere.
		for _, s := range slices.Backward(sites) {
			for _, address := range addressesOn(s) {
				fmt.Fprintf(&b, "[includeIf \"hasconfig:remote.*.url:%s\"]\n\tpath = %s\n", address, files[s.Host])
			}
		}
	}
	if unanswered {
		tries++
	} else {
		tries = 0
	}
	if err := errors.Join(errs...); err != nil && !unanswered {
		return false, err
	}
	write("names", fmt.Sprintf(authorHead, state, tries)+b.String())
	entries, err := os.ReadDir(dir)
	errs = append(errs, err)
	for _, e := range entries {
		if ours := e.Name() == nobody || strings.HasSuffix(e.Name(), ".gitconfig"); ours && !slices.Contains(keep, e.Name()) {
			errs = append(errs, os.Remove(filepath.Join(dir, e.Name())))
		}
	}
	return true, errors.Join(errs...)
}

// askAuthor has a file with the name of the account of a site. That of the same
// account stays when the site does not answer.
func (m *Manager) askAuthor(ctx context.Context, s Site, path string) error {
	head := "# " + m.accountOf(s) + "\n"
	old, err := readSmall(path)
	known := err == nil && strings.HasPrefix(string(old), head)
	if info, err := os.Stat(path); known && err == nil && time.Since(info.ModTime()) < authorAge {
		return nil
	}
	name, email, err := m.authorOn(ctx, s)
	if err == nil {
		err = common.WriteFile(path, []byte(head+"[user]\n\tname = "+gitQuote(name)+"\n\temail = "+gitQuote(email)+"\n"), 0o600)
	}
	if known {
		return nil
	}
	return err
}

// accountOf tells the accounts of a site apart, also those of a token that does
// not say whose it is.
func (m *Manager) accountOf(s Site) string {
	of := []string{s.CLI, s.Host, s.Account}
	if s.Account == "" {
		for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN"} {
			of = append(of, os.Getenv(name))
		}
		for _, c := range siteCLIs {
			if data, err := readSmall(filepath.Join(m.cfg.Home, filepath.FromSlash(c.file))); err == nil && c.name == s.CLI {
				of = append(of, string(data))
			}
		}
	}
	return digest(of...)
}

func digest(of ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(of, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// authorHead starts "names" with what it was made from, and how many times in a
// row a site did not answer.
const authorHead = "# hauth %s %d\n# Your own settings come first: git config --global user.name, and user.email\n"

// authorState changes with the accounts, and with the user's own settings.
func (m *Manager) authorState() string {
	of := []string{}
	for _, s := range m.Sites() {
		of = append(of, m.accountOf(s), s.SSH)
	}
	for _, path := range ownSettings(m.cfg.Home) {
		if info, err := os.Stat(path); err == nil {
			of = append(of, path, info.ModTime().String(), fmt.Sprint(info.Size()))
		}
	}
	return digest(of...)
}

// authorsDue tells whether SetAuthors has something to do, without running
// anything, and how many times in a row a site did not answer.
func (m *Manager) authorsDue() (tries int, due bool) {
	path := filepath.Join(filepath.Dir(authorConfig(m.cfg.Home)), "names")
	data, err := readSmall(path)
	if err != nil {
		return 0, true
	}
	var state string
	if _, err := fmt.Sscanf(string(data), "# hauth %s %d\n", &state, &tries); err != nil || state != m.authorState() {
		return 0, true
	}
	wait := authorAge
	if tries > 0 {
		wait = min(time.Minute<<min(tries-1, 6), time.Hour)
	}
	info, err := os.Stat(path)
	return tries, err != nil || time.Since(info.ModTime()) > wait
}

// followAuthors keeps SetAuthors done beside a server that runs as in
// runAsInit, which collects the end of every child: another process does it.
func (m *Manager) followAuthors(ctx context.Context) {
	for {
		if _, due := m.authorsDue(); due {
			cmd := exec.CommandContext(ctx, m.cfg.Self, "remote", "set-authors")
			cmd.Env = append(os.Environ(), "HOME="+m.cfg.Home)
			cmd.Stderr = os.Stderr
			_ = cmd.Run()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
}

// Author is who an agent makes commits as in the repositories of a site, or in
// a project without a remote. It is empty when git would refuse.
func (m *Manager) Author(ctx context.Context, host string) string {
	args := []string{"config", "--get-regexp", `^user\.(name|email)$`}
	if host != "" {
		args = append([]string{"-c", "remote.origin.url=https://" + host + "/owner/name"}, args...)
	}
	set := settings(gitOutput(ctx, m.cfg.Home, cmp.Or(os.Getenv(gitSystem), authorConfig(m.cfg.Home)), args...))
	if set["user.name"] == "" || set["user.email"] == "" {
		return ""
	}
	return set["user.name"] + " <" + set["user.email"] + ">"
}

// gitOutput runs git outside of any repository, for a home directory, with the
// file for the settings of the system, or git's own.
func gitOutput(ctx context.Context, home, system string, args ...string) string {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = "/"
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, gitSystem+"=") })
	if home != "" {
		cmd.Env = append(cmd.Env, "HOME="+home)
	}
	if system != "" {
		cmd.Env = append(cmd.Env, gitSystem+"="+system)
	}
	out, _ := cmd.Output()
	return string(out)
}

// systemSettings is the file that git has the settings of the system in, which
// depends on who built it.
func systemSettings(ctx context.Context) string {
	out := gitOutput(ctx, "", "", "config", "--system", "--show-origin", "--null", "--list")
	origin, _, _ := strings.Cut(out, "\x00")
	if path, ok := strings.CutPrefix(origin, "file:"); ok && filepath.IsAbs(path) {
		return path
	}
	return "/etc/gitconfig"
}

func ownSettings(home string) []string {
	return []string{filepath.Join(home, ".gitconfig"), filepath.Join(cmp.Or(os.Getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config")), "git", "config")}
}

// OwnAuthor is what the user told git about who makes commits: user.name,
// user.email and user.useconfigonly. hauth then says nothing: half a name of
// its own would not fit the other half.
func (m *Manager) OwnAuthor(ctx context.Context) map[string]string {
	return settings(gitOutput(ctx, m.cfg.Home, os.DevNull, "config", "--get-regexp", `^user\.(name|email|useconfigonly)$`))
}

// settings reads what `git config --get-regexp` prints.
func settings(out string) map[string]string {
	set := map[string]string{}
	for line := range strings.Lines(out) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		set[k] = v // the last one counts
	}
	return set
}

// authorOn asks a site for the name of the account and the address that it
// recognizes in commits.
func (m *Manager) authorOn(ctx context.Context, s Site) (name, email string, err error) {
	bin, err := m.lookPath(s.CLI)
	if err != nil {
		return "", "", err
	}
	out, err := m.ask(ctx, s, bin, "user")
	if err != nil {
		return "", "", err
	}
	var u struct {
		Name        string `json:"name"`
		Email       string `json:"email"` // on GitHub, only one that everybody sees
		ID          int64  `json:"id"`
		Login       string `json:"login"`        // GitHub
		Username    string `json:"username"`     // GitLab
		CommitEmail string `json:"commit_email"` // GitLab
	}
	if err := json.Unmarshal([]byte(out), &u); err != nil {
		return "", "", fmt.Errorf("unexpected answer: %w", err)
	}
	email = cmp.Or(u.CommitEmail, u.Email)
	if email == "" && s.CLI == "gh" && u.Login != "" {
		email = fmt.Sprintf("%d+%s@users.noreply.%s", u.ID, u.Login, s.Host)
	}
	if name = cmp.Or(u.Name, u.Login, u.Username); name == "" || email == "" {
		return "", "", errors.New("it did not tell the name of the account")
	}
	return name, email, nil
}

// addressesOn are the patterns of the addresses that repositories of a site
// have.
func addressesOn(s Site) []string {
	name, _, port := strings.Cut(s.Host, ":")
	web, overSSH := []string{s.Host}, []string{name}
	if !port {
		web = append(web, name+":443")
	}
	switch name { // also as people write it, and where port 22 is closed
	case "github.com":
		web = append(web, "GitHub.com", "gist.github.com")
		overSSH = append(overSSH, "GitHub.com", "ssh.github.com")
	case "gitlab.com":
		web = append(web, "GitLab.com")
		overSSH = append(overSSH, "GitLab.com", "altssh.gitlab.com")
	}
	if clean, err := adapter.CleanHost(s.SSH); err == nil {
		if clean, _, _ = strings.Cut(clean, ":"); clean != name {
			overSSH = append(overSSH, clean)
		}
	}
	var out []string
	for _, h := range web {
		out = append(out, "https://"+h+"/**", "https://*@"+h+"/**")
	}
	for _, h := range overSSH {
		out = append(out, h+":*/**", "*@"+h+":*/**", "ssh://"+h+"/**", "ssh://*@"+h+"/**", "ssh://"+h+":*/**", "ssh://*@"+h+":*/**")
	}
	return out
}

// choosesBySite tells whether this git reads hasconfig, which came with 2.36.
func choosesBySite(version string) bool {
	var major, minor int
	_, err := fmt.Sscanf(version, "git version %d.%d", &major, &minor)
	return err == nil && (major > 2 || major == 2 && minor >= 36)
}

func gitQuote(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
