package remote

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const refused = "refused"

// commitIn is who git makes a commit as in a new repository with these remotes,
// started by hauth for this home.
func commitIn(t *testing.T, home string, remotes ...string) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "HOME="+home, gitSystem+"="+authorConfig(home))
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := git("init", "-q"); err != nil {
		t.Fatalf("git init: %s", out)
	}
	for i, url := range remotes {
		if out, err := git("remote", "add", string(rune('a'+i)), url); err != nil {
			t.Fatalf("git remote add: %s", out)
		}
	}
	if out, err := git("commit", "-q", "--allow-empty", "-m", "x"); err != nil {
		if !strings.Contains(out, "tell me who you are") {
			t.Errorf("git commit: %s", out)
		}
		return refused
	}
	out, _ := git("log", "-1", "--format=%an <%ae>")
	return out
}

// authorTest is a home directory with git, and sites that answer from a map.
type authorTest struct {
	*testing.T
	m       *Manager
	home    string
	answers map[string]string
	asked   int
}

const (
	asMe   = `Jo "J" Do\e <7+me@users.noreply.github.com>`
	asCorp = "jo <jo@corp.example>"
	asWork = "Jo at work <8-jo@users.noreply.gitlab.example.com>"
)

func newAuthorTest(t *testing.T) *authorTest {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}
	noSiteEnv(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	m, _, home := newTest(t)
	for _, cli := range []string{"gh", "glab"} {
		writeUnder(t, "#!/bin/sh\n", home, ".local", "bin", cli) // found, never run
	}
	a := &authorTest{T: t, m: m, home: home, answers: map[string]string{
		"github.com":              `{"id":7,"login":"me","name":"Jo \"J\" Do\\e\n","email":null}`,
		"ghe.example.com":         `{"id":8,"login":"jo","name":"","email":"jo@corp.example"}`,
		"gitlab.example.com:8443": `{"username":"jo","name":"Jo at work","email":"private@corp.example","commit_email":"8-jo@users.noreply.gitlab.example.com"}`,
	}}
	m.cfg.Runner = func(_ context.Context, name string, args ...string) (string, string, int, error) {
		a.asked++
		host := args[2]
		if name == "env" {
			host = strings.TrimPrefix(args[0], "GITLAB_HOST=")
		}
		if out, ok := a.answers[host]; ok && args[len(args)-1] == "user" {
			return out, "", 0, nil
		}
		return "", "HTTP 502", 1, nil
	}
	return a
}

func (a *authorTest) signIn(gh, glab string) {
	a.Helper()
	for path, text := range map[string]string{".config/gh/hosts.yml": gh, ".config/glab-cli/config.yml": glab} {
		if text == "" {
			_ = os.Remove(filepath.Join(a.home, path))
			continue
		}
		writeUnder(a.T, text, a.home, path)
	}
}

func (a *authorTest) set() {
	a.Helper()
	if _, err := a.m.SetAuthors(a.Context()); err != nil {
		a.Error(err)
	}
}

func (a *authorTest) expect(when string, want map[string]string) {
	a.Helper()
	for remotes, who := range want {
		if got := commitIn(a.T, a.home, strings.Fields(remotes)...); got != who {
			a.Errorf("%s, %q: %s, want %s", when, remotes, got, who)
		}
	}
}

// later makes what hauth wrote older than it is.
func (a *authorTest) later(by time.Duration) {
	a.Helper()
	paths, _ := filepath.Glob(filepath.Join(a.home, authorDir, "*"))
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			a.Fatal(err)
		}
		if err := os.Chtimes(path, time.Time{}, info.ModTime().Add(-by)); err != nil {
			a.Fatal(err)
		}
	}
}

func TestCommitsCarryTheAccountOfTheSite(t *testing.T) {
	a := newAuthorTest(t)
	a.set()
	if got := a.m.Author(t.Context(), ""); got != "" {
		t.Errorf("signed out, commits as %s", got)
	}

	a.signIn(ghFile, strings.Replace(glabFile, "gitlab.example.com:8443:\n", "gitlab.example.com:8443:\n        ssh_host: ssh.example.com\n", 1))
	for range 3 {
		a.set()
	}
	if a.asked != 3 {
		t.Errorf("asked %d times about three accounts", a.asked)
	}
	a.expect("signed in", map[string]string{
		"":                                     asMe,
		"https://github.com/a/b.git":           asMe,
		"git@github.com:a/b":                   asMe,
		"github.com:a/b":                       asMe,
		"https://ghe.example.com/a/b":          asCorp,
		"git@ghe.example.com:a/b.git":          asCorp,
		"ssh://git@ssh.github.com:443/a/b.git": asMe,
		"https://gitlab.example.com:8443/a/sub/b.git":   asWork,
		"https://x@gitlab.example.com:8443/a/b":         asWork,
		"git@gitlab.example.com:a/sub/b.git":            asWork,
		"git@ssh.example.com:a/sub/b.git":               asWork,
		"ssh://git@gitlab.example.com:2222/a/sub/b.git": asWork,
		"https://github.com/a/b git@github.com:me/b":    asMe,
		"https://GitHub.com/a/b":                        asMe,
		"https://gist.github.com/a.git":                 asMe,
		// Elsewhere, and between two sites, the first account.
		"https://codeberg.org/a/b": asMe,
		"gh:a/b":                   asMe,
		"/srv/git/b.git":           asMe,
		"https://gitlab.example.com.evil.example:8443/a":                  asMe,
		"https://github.com/a/b https://ghe.example.com/a/b":              asMe,
		"https://ghe.example.com/a/b https://github.com/a/b":              asMe,
		"https://gitlab.example.com:8443/a/b https://ghe.example.com/a/b": asCorp,
	})
	for host, want := range map[string]string{"": asMe, "github.com": asMe, "ghe.example.com": asCorp, "gitlab.example.com:8443": asWork, "codeberg.org": asMe} {
		if got := a.m.Author(t.Context(), host); got != want {
			t.Errorf("Author(%q) = %s, want %s", host, got, want)
		}
	}
	for _, path := range ownSettings(a.home) {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("hauth wrote in the user's %s", path)
		}
	}

	a.signIn("", glabFile)
	a.set()
	a.expect("signed out of GitHub", map[string]string{"": asWork, "https://github.com/a/b": asWork, "https://gitlab.example.com:8443/a/b": asWork})
	a.signIn("", "")
	a.set()
	if got := a.m.Author(t.Context(), "gitlab.example.com:8443"); got != "" {
		t.Errorf("signed out again, commits as %s", got)
	}
	if left, _ := os.ReadDir(filepath.Join(a.home, authorDir)); len(left) != 2 {
		t.Errorf("left once signed out: %v", left)
	}
}

func TestSiteThatDoesNotAnswer(t *testing.T) {
	a := newAuthorTest(t)
	a.signIn(ghFile, "")
	delete(a.answers, "ghe.example.com")
	try := func(asked int) {
		t.Helper()
		a.asked = 0
		_, err := a.m.SetAuthors(t.Context())
		if a.asked != asked || asked > 0 != (err != nil) {
			t.Errorf("asked %d times, want %d: %v", a.asked, asked, err)
		}
	}
	a.asked = 0
	if _, err := a.m.SetAuthors(t.Context()); err == nil || !strings.Contains(err.Error(), "ghe.example.com: HTTP 502") {
		t.Errorf("a site that does not answer: %v", err)
	}
	a.expect("no answer", map[string]string{"": asMe, "https://ghe.example.com/a/b": refused})
	try(0)
	a.later(61 * time.Second)
	try(1)
	a.later(61 * time.Second)
	try(0) // less and less often
	a.later(61 * time.Second)
	a.answers["ghe.example.com"] = `{"id":8,"login":"jo","name":"","email":"jo@corp.example"}`
	a.set()
	a.expect("it answers again", map[string]string{"https://ghe.example.com/a/b": asCorp})

	// Its last answer about the same account stays good.
	delete(a.answers, "ghe.example.com")
	a.answers["github.com"] = `{"id":7,"login":"me","name":"Jo New","email":null}`
	a.later(authorAge + time.Minute)
	a.set()
	a.expect("a day later", map[string]string{"": "Jo New <7+me@users.noreply.github.com>", "https://ghe.example.com/a/b": asCorp})

	// It does not for another account.
	a.signIn(strings.Replace(ghFile, "user: jo", "user: ann", 1), "")
	if _, err := a.m.SetAuthors(t.Context()); err == nil {
		t.Error("nobody told the name of the new account")
	}
	a.expect("another account", map[string]string{"https://ghe.example.com/a/b": refused})
}

// A token of the environment does not say whose it is.
func TestAuthorOfAToken(t *testing.T) {
	a := newAuthorTest(t)
	t.Setenv("GH_TOKEN", "one")
	a.set()
	a.expect("a token", map[string]string{"https://github.com/a/b": asMe})
	delete(a.answers, "github.com")
	a.later(authorAge + time.Minute)
	a.set()
	a.expect("the same token, no answer", map[string]string{"https://github.com/a/b": asMe})
	t.Setenv("GH_TOKEN", "two")
	if _, err := a.m.SetAuthors(t.Context()); err == nil {
		t.Error("nobody told whose the new token is")
	}
	a.expect("another token, no answer", map[string]string{"https://github.com/a/b": refused})
}

// Whatever the user tells git wins, wherever they do, before or after hauth.
func TestOwnNameWins(t *testing.T) {
	const mine, asMine = "[user]\n\tname = Mine\n\temail = me@mine.example\n", "Mine <me@mine.example>"
	for name, test := range map[string]struct {
		files map[string]string
		want  string
	}{
		"usual file":          {map[string]string{".gitconfig": mine}, asMine},
		"XDG file":            {map[string]string{".config/git/config": mine}, asMine},
		"XDG beside usual":    {map[string]string{".config/git/config": mine, ".gitconfig": "[alias]\n\tst = status\n"}, asMine},
		"byte order mark":     {map[string]string{".gitconfig": "\xef\xbb\xbf" + mine}, asMine},
		"included":            {map[string]string{".gitconfig": "[include]\n\tpath = mine\n", "mine": mine}, asMine},
		"no name on purpose":  {map[string]string{".gitconfig": "[user]\n\tuseConfigOnly = true\n"}, refused},
		"name, no address":    {map[string]string{".gitconfig": "[user]\n\tname = Mine\n\tuseConfigOnly = true\n"}, refused},
		"only other settings": {map[string]string{".gitconfig": "[alias]\n\tst = status\n"}, asMe},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAuthorTest(t)
			a.signIn(ghFile, "")
			a.set()
			for path, text := range test.files {
				writeUnder(t, text, a.home, path)
			}
			if test.want == asMine {
				a.expect("at once", map[string]string{"": asMine, "https://github.com/a/b": asMine})
			}
			a.set()
			a.expect("then", map[string]string{"": test.want, "https://github.com/a/b": test.want})
			for path, text := range test.files {
				if now, _ := os.ReadFile(filepath.Join(a.home, path)); string(now) != text {
					t.Errorf("%s changed: %q", path, now)
				}
			}
		})
	}
}

func TestUseAuthors(t *testing.T) {
	a := newAuthorTest(t)
	t.Chdir(a.home) // out of any repository
	if err := UseAuthors(a.home); err != nil || os.Getenv(gitSystem) != authorConfig(a.home) {
		t.Errorf("git reads %q: %v", os.Getenv(gitSystem), err)
	}
	system := "[include]\n\tpath = " + gitQuote(systemSettings(t.Context())) + "\n"
	if data, err := os.ReadFile(authorConfig(a.home)); err != nil || !strings.HasSuffix(string(data), system) {
		t.Errorf("the settings of the system do not come last: %q, %v", data, err)
	}
	// What a program adds to the settings of the system lasts.
	if out, err := exec.Command("git", "config", "--system", "hauth.test", "kept").CombinedOutput(); err != nil {
		t.Fatalf("git config --system: %s", out)
	}
	a.signIn(ghFile, "")
	a.set()
	if err := UseAuthors(a.home); err != nil {
		t.Error(err)
	}
	if out, _ := exec.Command("git", "config", "hauth.test").Output(); strings.TrimSpace(string(out)) != "kept" {
		t.Errorf("a setting of the system became %q", out)
	}
	if got := a.m.Author(t.Context(), ""); got != asMe {
		t.Errorf("Author = %s", got)
	}
	t.Setenv(gitSystem, "/elsewhere/"+authorDir+"/config")
	if err := UseAuthors(a.home); err != nil || os.Getenv(gitSystem) != authorConfig(a.home) {
		t.Errorf("that of another home stays: %q, %v", os.Getenv(gitSystem), err)
	}
	t.Setenv(gitSystem, "/srv/gitconfig")
	if err := UseAuthors(a.home); err != nil || os.Getenv(gitSystem) != "/srv/gitconfig" {
		t.Errorf("a choice of the user became %q: %v", os.Getenv(gitSystem), err)
	}
}

func TestChoosesBySite(t *testing.T) {
	for version, want := range map[string]bool{
		"git version 2.34.1\n": false, "git version 2.36.0": true, "git version 2.39.5 (Apple Git-154)": true, "git version 3.0": true, "git version 1.99.2": false, "": false,
	} {
		if got := choosesBySite(version); got != want {
			t.Errorf("%q: %v", version, got)
		}
	}
}

// git stash has a name of its own for whoever has none, but not for an empty one.
func TestStashAnywhere(t *testing.T) {
	a := newAuthorTest(t)
	a.signIn(ghFile, glabFile)
	a.set()
	for _, url := range []string{"https://codeberg.org/a/b", "/srv/git/b.git", "https://github.com/a/b"} {
		dir := t.TempDir()
		writeUnder(t, "x", dir, "f")
		for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", url}, {"commit", "-q", "--allow-empty", "-m", "x"}, {"add", "f"}, {"stash"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir, cmd.Env = dir, append(os.Environ(), "HOME="+a.home, gitSystem+"="+authorConfig(a.home))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s: git %s: %s", url, args[0], out)
			}
		}
	}
}
