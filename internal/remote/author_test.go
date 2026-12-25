package remote

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// authorIn is who git makes commits as in a new repository with this remote.
func authorIn(t *testing.T, home, remote string) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "HOME="+home)
		out, _ := cmd.CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if remote != "" {
		git("remote", "add", "origin", remote)
	}
	return git("config", "user.name") + " <" + git("config", "user.email") + ">"
}

func TestSetAuthors(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}
	noSiteEnv(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	m, _, home := newTest(t)
	for _, cli := range []string{"gh", "glab"} {
		writeUnder(t, "#!/bin/sh\n", home, ".local", "bin", cli) // found, never run
	}
	answers := map[string]string{
		"github.com":              `{"id":7,"login":"me","name":"Jo \"J\" Do\\e\n","email":null}`,
		"ghe.example.com":         `{"id":8,"login":"jo","name":"","email":"jo@corp.example"}`,
		"gitlab.example.com:8443": `{"username":"jo","name":"Jo at work","email":"private@corp.example","commit_email":"8-jo@users.noreply.gitlab.example.com"}`,
	}
	asked := 0
	m.cfg.Runner = func(_ context.Context, name string, args ...string) (string, string, int, error) {
		asked++
		host := args[2]
		if name == "env" {
			host = strings.TrimPrefix(args[0], "GITLAB_HOST=")
		}
		if out, ok := answers[host]; ok && args[len(args)-1] == "user" {
			return out, "", 0, nil
		}
		return "", "HTTP 502", 1, nil
	}
	set := func() error { t.Helper(); return m.SetAuthors(t.Context()) }
	expect := func(when string, want map[string]string) {
		t.Helper()
		for remote, who := range want {
			if got := authorIn(t, home, remote); got != who {
				t.Errorf("%s, %q: %s, want %s", when, remote, got, who)
			}
		}
	}

	if err := set(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".gitconfig")); err == nil {
		t.Error("signed out, and git has new settings")
	}

	writeUnder(t, "[alias]\n\tst = status\n", home, "dotfiles", "gitconfig")
	if err := os.Symlink("dotfiles/gitconfig", filepath.Join(home, ".gitconfig")); err != nil {
		t.Fatal(err)
	}
	writeUnder(t, ghFile, home, ".config", "gh", "hosts.yml")
	writeUnder(t, glabFile, home, ".config", "glab-cli", "config.yml")
	const (
		me   = `Jo "J" Do\e <7+me@users.noreply.github.com>`
		corp = "jo <jo@corp.example>"
		work = "Jo at work <8-jo@users.noreply.gitlab.example.com>"
	)
	for range 2 {
		if err := set(); err != nil {
			t.Error(err)
		}
	}
	if asked != 3 {
		t.Errorf("asked %d times about three accounts", asked)
	}
	expect("signed in", map[string]string{
		"":                            me,
		"https://github.com/a/b.git":  me,
		"https://other.example/a/b":   me,
		"https://ghe.example.com/a/b": corp,
		"git@ghe.example.com:a/b.git": corp,
		"https://gitlab.example.com:8443/a/sub/b.git":    work,
		"https://x@gitlab.example.com:8443/a/b":          work,
		"git@gitlab.example.com:a/sub/b.git":             work,
		"ssh://git@gitlab.example.com:2222/a/sub/b.git":  work,
		"https://gitlab.example.com.evil.example:8443/a": me,
	})
	for host, want := range map[string]string{"": me, "github.com": me, "ghe.example.com": corp, "gitlab.example.com:8443": work} {
		if got := m.Author(t.Context(), host); got != want {
			t.Errorf("Author(%q) = %s, want %s", host, got, want)
		}
	}
	if to, err := os.Readlink(filepath.Join(home, ".gitconfig")); err != nil || to != "dotfiles/gitconfig" {
		t.Errorf("the link to the user's settings is gone: %v", err)
	}
	if raw, _ := os.ReadFile(filepath.Join(home, ".gitconfig")); strings.Count(string(raw), "[include]") != 1 || !strings.Contains(string(raw), "st = status") {
		t.Errorf("settings:\n%s", raw)
	}

	// Another account on one site, whose name cannot be read now: rather none
	// than that of the one before, or of another site.
	writeUnder(t, strings.Replace(ghFile, "user: jo", "user: ann", 1), home, ".config", "gh", "hosts.yml")
	delete(answers, "ghe.example.com")
	if err := set(); err == nil || !strings.Contains(err.Error(), "ghe.example.com: HTTP 502") {
		t.Errorf("a site that does not answer: %v", err)
	}
	expect("another account", map[string]string{"": me, "https://ghe.example.com/a/b": " <>", "https://gitlab.example.com:8443/a/b": work})

	if err := os.Remove(filepath.Join(home, ".config", "gh", "hosts.yml")); err != nil {
		t.Fatal(err)
	}
	if err := set(); err != nil {
		t.Error(err)
	}
	expect("signed out of GitHub", map[string]string{"": work, "https://github.com/a/b": work})
	if err := os.Remove(filepath.Join(home, ".config", "glab-cli", "config.yml")); err != nil {
		t.Fatal(err)
	}
	if err := set(); err != nil {
		t.Error(err)
	}
	expect("signed out", map[string]string{"": " <>"})

	writeUnder(t, ghFile, home, ".config", "gh", "hosts.yml")
	if err := set(); err == nil {
		t.Error("the second site still does not answer")
	}
	for k, v := range map[string]string{"user.name": "Mine", "user.email": "me@mine.example"} {
		cmd := exec.Command("git", "config", "--file", filepath.Join(home, ".gitconfig"), k, v)
		cmd.Dir = home
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	expect("with a name of their own", map[string]string{"": "Mine <me@mine.example>", "https://github.com/a/b": "Mine <me@mine.example>"})
	asked = 0
	if err := set(); err != nil || asked != 0 {
		t.Errorf("asked %d times for somebody who has a name: %v", asked, err)
	}
}

func TestChoosesBySite(t *testing.T) {
	for version, want := range map[string]bool{
		"git version 2.34.1": false, "git version 2.36.0": true, "git version 2.39.5 (Apple Git-154)": true, "git version 3.0": true, "git version 1.99.2": false, "": false,
	} {
		if got := choosesBySite(version); got != want {
			t.Errorf("%q: %v", version, got)
		}
	}
}
