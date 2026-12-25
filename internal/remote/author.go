package remote

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
// Below a home directory, authorDir has the file that git reads, "config", one
// with the name for each site, and what "config" needs to choose. The rule is
// that no repository of a site gets the name of another account. Where hauth
// is not sure, git has an empty name, with which it refuses to commit.
const (
	authorDir = ".config/git/hauth"
	gitSystem = "GIT_CONFIG_SYSTEM"
	nobody    = "nobody"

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
	if at := os.Getenv(gitSystem); at != "" && at != path {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		// The settings of the system count from the start.
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := common.WriteFile(path, []byte(includeSystem(systemSettings(context.Background()))), 0o600); err != nil {
			return err
		}
	}
	return os.Setenv(gitSystem, path)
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
	path := authorConfig(m.cfg.Home)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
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
	system := systemSettings(ctx)
	var sites []Site
	if !namesThemself(ctx, m.cfg.Home, system) {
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
	keep := []string{"config"}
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
	include := func(b *strings.Builder, patterns []string, file string) {
		for _, p := range patterns {
			fmt.Fprintf(b, "[includeIf \"hasconfig:remote.*.url:%s\"]\n\tpath = %s\n", p, file)
		}
	}
	bySite := choosesBySite(gitOutput(ctx, m.cfg.Home, "", "version"))
	if first := slices.IndexFunc(sites, func(s Site) bool { return files[s.Host] != nobody }); first >= 0 && (bySite || len(sites) == 1) {
		fmt.Fprintf(&b, "[include]\n\tpath = %s\n", files[sites[first].Host])
	}
	if bySite && len(sites) > 0 {
		write(nobody, "[user]\n\tname = \"\"\n\temail = \"\"\n")
		keep = append(keep, nobody)
		include(&b, []string{"**"}, nobody)
		for _, s := range sites {
			include(&b, addressesOn(s), files[s.Host])
		}
		// With remotes on two sites, nothing says which one the work is for.
		for i, s := range sites {
			var others strings.Builder
			for j, other := range sites {
				if i != j {
					include(&others, addressesOn(other), nobody)
				}
			}
			if others.Len() > 0 {
				file := s.Host + ".others"
				write(file, others.String())
				keep = append(keep, file)
				include(&b, addressesOn(s), file)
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
	write("config", fmt.Sprintf(authorHead, state, tries)+b.String()+includeSystem(system))
	entries, err := os.ReadDir(dir)
	errs = append(errs, err)
	for _, e := range entries {
		if !slices.Contains(keep, e.Name()) {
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

// authorHead starts the file that git reads with what it was made from, and how
// many times in a row a site did not answer.
const authorHead = "# hauth %s %d\n# Your own settings come first: git config --global user.name, and user.email\n"

// authorState changes with the accounts, and with the user's own settings.
func (m *Manager) authorState() string {
	of := []string{}
	for _, s := range m.Sites() {
		of = append(of, m.accountOf(s), s.SSH)
	}
	for _, path := range append(ownSettings(m.cfg.Home), "/etc/gitconfig") {
		if info, err := os.Stat(path); err == nil {
			of = append(of, path, info.ModTime().String(), fmt.Sprint(info.Size()))
		}
	}
	return digest(of...)
}

// authorsDue tells whether SetAuthors has something to do, without running
// anything, and how many times in a row a site did not answer.
func (m *Manager) authorsDue() (tries int, due bool) {
	path := authorConfig(m.cfg.Home)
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
	system := cmp.Or(os.Getenv(gitSystem), authorConfig(m.cfg.Home))
	set := map[string]string{}
	for line := range strings.Lines(gitOutput(ctx, m.cfg.Home, system, args...)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		set[k] = v // the last one counts
	}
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

func includeSystem(path string) string { return "[include]\n\tpath = " + gitQuote(path) + "\n" }

func ownSettings(home string) []string {
	return []string{filepath.Join(home, ".gitconfig"), filepath.Join(cmp.Or(os.Getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config")), "git", "config")}
}

// namesThemself tells whether the user, or the system, has something to say
// about who makes commits. Half a name from hauth would not fit the other half.
func namesThemself(ctx context.Context, home, system string) bool {
	return strings.TrimSpace(gitOutput(ctx, home, system, "config", "--get-regexp", `^user\.(name|email|useconfigonly)$`)) != ""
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
// have. Others get no name.
func addressesOn(s Site) []string {
	name, _, _ := strings.Cut(s.Host, ":")
	overSSH := []string{name}
	switch name { // where port 22 is closed
	case "github.com":
		overSSH = append(overSSH, "ssh.github.com")
	case "gitlab.com":
		overSSH = append(overSSH, "altssh.gitlab.com")
	}
	if clean, err := adapter.CleanHost(s.SSH); err == nil {
		if clean, _, _ = strings.Cut(clean, ":"); clean != name {
			overSSH = append(overSSH, clean)
		}
	}
	out := []string{"https://" + s.Host + "/**", "https://*@" + s.Host + "/**"}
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
