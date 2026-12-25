package remote

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
)

// authorDir is where hauth writes who makes commits, below a home directory:
// a file for each site, and the one that git reads, which chooses among them.
const authorDir = ".config/git/hauth"

// authorInclude is what the user's own git settings start with. What follows
// it wins, so that nothing they set is ever overridden.
const authorInclude = "[include]\n\tpath = ~/" + authorDir + "/config\n"

// SetAuthors has git make commits as the accounts signed in to: each in the
// repositories of its site, and the first one in those of no known site. It
// asks a site once for each account, and leaves alone a user who told git
// their name.
func (m *Manager) SetAuthors(ctx context.Context) error {
	if _, err := exec.LookPath("git"); err != nil {
		return nil
	}
	dir := filepath.Join(m.cfg.Home, filepath.FromSlash(authorDir))
	files, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	sites := m.Sites()
	if len(sites) == 0 && len(files) == 0 || m.git(ctx, "config", "--global", "user.email") != "" || m.git(ctx, "config", "--system", "user.email") != "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var errs []error
	config := "# Written by hauth from the accounts signed in to. To use another name:\n# git config --global user.name, and user.email\n"
	keep := []string{"config"}
	// Without a choice by site, a first account would sign the work of all.
	first := len(sites) == 1 || choosesBySite(m.git(ctx, "version"))
	for _, s := range sites {
		if clean, err := adapter.CleanHost(s.Host); err != nil || clean != s.Host {
			continue
		}
		file := s.Host + ".gitconfig"
		path := filepath.Join(dir, file)
		head := "# " + s.Account + "\n"
		// A token of the environment does not say whose it is.
		if old, err := readSmall(path); err != nil || s.Account == "" || !strings.HasPrefix(string(old), head) {
			name, email, err := m.authorOn(ctx, s)
			if err == nil {
				err = common.WriteFile(path, []byte(head+"[user]\n\tname = "+gitQuote(name)+"\n\temail = "+gitQuote(email)+"\n"), 0o600)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", s.Host, err))
				file = "nobody"
			}
		}
		if first && file != "nobody" {
			config += "[include]\n\tpath = " + file + "\n"
			first = false
		}
		for _, address := range addressesOn(s.Host) {
			config += "[includeIf \"hasconfig:remote.*.url:" + address + "\"]\n\tpath = " + file + "\n"
		}
		keep = append(keep, file)
	}
	if slices.Contains(keep, "nobody") {
		// git refuses to commit without a name, where that of another site would
		// be wrong.
		errs = append(errs, common.WriteFile(filepath.Join(dir, "nobody"), []byte("[user]\n\tname = \"\"\n\temail = \"\"\n"), 0o600))
	}
	for _, f := range files {
		if !slices.Contains(keep, f.Name()) {
			errs = append(errs, os.Remove(filepath.Join(dir, f.Name())))
		}
	}
	errs = append(errs, common.WriteFile(filepath.Join(dir, "config"), []byte(config), 0o600), m.includeAuthors())
	return errors.Join(errs...)
}

// Author is who git makes commits as in the repositories of a site, or in a new
// project without one. It is empty when git does not know.
func (m *Manager) Author(ctx context.Context, host string) string {
	config := []string{"config"}
	if host != "" {
		config = []string{"-c", "remote.origin.url=https://" + host + "/owner/name", "config"}
	}
	name, email := m.git(ctx, append(config, "user.name")...), m.git(ctx, append(config, "user.email")...)
	if name == "" || email == "" {
		return ""
	}
	return name + " <" + email + ">"
}

// git runs git outside of any repository, for this home.
func (m *Manager) git(ctx context.Context, args ...string) string {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = "/"
	cmd.Env = append(os.Environ(), "HOME="+m.cfg.Home)
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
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
func addressesOn(host string) []string {
	name, _, _ := strings.Cut(host, ":")
	return []string{
		"https://" + host + "/**", "https://*@" + host + "/**",
		"git@" + name + ":*/**", "ssh://git@" + name + "/**", "ssh://git@" + name + ":*/**",
	}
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

var includesAuthors = regexp.MustCompile(`(?m)^\s*path\s*=\s*"?~/` + regexp.QuoteMeta(authorDir) + `/config\b`)

// includeAuthors has the user's git settings start with those of hauth.
func (m *Manager) includeAuthors() error {
	path := filepath.Join(m.cfg.Home, ".gitconfig")
	if to, err := filepath.EvalSymlinks(path); err == nil {
		path = to
	}
	mode := fs.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if includesAuthors.Match(old) {
		return nil
	}
	return common.WriteFile(path, append([]byte(authorInclude), old...), mode)
}
