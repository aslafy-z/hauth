package glab

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/session"
)

func testCfg(t *testing.T) common.Config {
	t.Helper()
	for _, k := range []string{"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "GITLAB_HOST", "GL_HOST"} {
		t.Setenv(k, "")
	}
	return common.Config{Home: t.TempDir(), StateDir: t.TempDir()}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
}

const (
	untouched = "git_protocol: ssh\nhosts:\n    gitlab.com:\n        api_protocol: https\n        token:\n"
	signedIn  = untouched + "    gitlab.example.com:\n        token: abc\n        user: jo\n"
)

func TestDeviceDetector(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/glab-device.txt")
	if err != nil {
		t.Fatal(err)
	}
	var code, url string
	success := false
	for _, e := range common.ReplayTranscript(New(testCfg(t)).Methods()[0].Detect(), raw) {
		switch e.Kind {
		case adapter.EventCode:
			code = e.Code
		case adapter.EventURL:
			url = e.URL
		case adapter.EventSuccess:
			success = true
		}
	}
	if code != "J7GH6JQ0" || url != "https://gitlab.com/oauth/device" || !success {
		t.Fatalf("code=%q url=%q success=%v", code, url, success)
	}
}

func TestProbe(t *testing.T) {
	cfg := testCfg(t)
	file := filepath.Join(cfg.Home, configPath)
	write(t, file, untouched)
	st, err := New(cfg).Probe(context.Background(), true)
	if err != nil || st.Source != adapter.SourceNone {
		t.Fatalf("a file with settings only: %+v, %v", st, err)
	}
	write(t, file, signedIn)
	st, _ = New(cfg).Probe(context.Background(), true)
	if st.Source != adapter.SourceFileExternal || st.Account != "jo" || len(st.Hosts) != 1 || st.Valid != adapter.ValidityUnknown {
		t.Fatalf("cheap: %+v", st)
	}
	for _, c := range []struct {
		code    int
		answers bool
		want    adapter.Validity
	}{{0, true, adapter.ValidityValid}, {1, true, adapter.ValidityInvalid}, {1, false, adapter.ValidityUnknown}} {
		cfg.Answers = func(_ context.Context, host string) bool { return c.answers && host == "gitlab.example.com" }
		cfg.Runner = func(_ context.Context, _ string, args ...string) (string, string, int, error) {
			if args[len(args)-1] != "gitlab.example.com" {
				t.Errorf("asked about %v", args)
			}
			return "", "gitlab.example.com\n  ✓ Logged in to gitlab.example.com as joe (config.yml)\n", c.code, nil
		}
		if st, _ = New(cfg).Probe(context.Background(), false); st.Valid != c.want {
			t.Errorf("%+v: %+v", c, st)
		}
	}
}

// glab notes when it last looked for a new version in the file that says who
// is signed in: that must not look like another login.
func TestIdentity(t *testing.T) {
	read := adapter.ReadIdentity(New(testCfg(t)))
	id := func(content string) string { return string(read(configPath, []byte(content))) }
	if id(signedIn) != id("last_update_check_timestamp: 2026\n"+signedIn) {
		t.Error("a setting changed who is signed in")
	}
	if id(signedIn) == id(strings.Replace(signedIn, "abc", "abd", 1)) {
		t.Error("another token is the same login")
	}
}

func TestStoreOnlyTakesTokens(t *testing.T) {
	f := New(testCfg(t)).(adapter.FileFilter)
	for content, want := range map[string]bool{
		untouched: false, signedIn: true,
		"hosts:\n    gitlab.com:\n        use_keyring: \"true\"\n        user: jo\n": false,
	} {
		if _, ok := f.FilterFile(configPath, []byte(content)); ok != want {
			t.Errorf("%q: %v", content, ok)
		}
	}
}

// A token is checked before it is stored: glab would keep a wrong one.
func TestTokenMethod(t *testing.T) {
	cfg := testCfg(t)
	calls := filepath.Join(cfg.Home, "calls")
	bin := filepath.Join(cfg.Home, "bin")
	write(t, filepath.Join(bin, "glab"), `#!/bin/sh
case "$1" in
api) echo "check $GITLAB_HOST $GITLAB_TOKEN" >>"`+calls+`"; [ "$GITLAB_TOKEN" = good ] ;;
auth) echo "store $4 $(cat)" >>"`+calls+`" ;;
esac
`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
	m, err := adapter.FindMethod(New(cfg), "https://gitlab.example.com:8443/x", "token")
	if err != nil {
		t.Fatal(err)
	}
	for token, want := range map[string]struct {
		state session.State
		calls string
	}{
		"good": {session.StateSucceeded, "check gitlab.example.com:8443 good\nstore gitlab.example.com:8443 good\n"},
		"bad":  {session.StateFailed, "check gitlab.example.com:8443 bad\n"},
	} {
		_ = os.Remove(calls)
		asked, page := make(chan bool, 1), make(chan string, 1)
		s, err := session.Start(context.Background(), "glab", m, session.Options{Home: cfg.Home, StateDir: cfg.StateDir, OnEvent: func(e adapter.Event) {
			switch e.Kind {
			case adapter.EventPrompt:
				asked <- true
			case adapter.EventURL:
				page <- e.URL
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-asked:
		case <-time.After(10 * time.Second):
			t.Fatal("it did not ask for the token")
		}
		if err := s.SendLine(token); err != nil {
			t.Fatal(err)
		}
		<-s.Done()
		got, _ := os.ReadFile(calls)
		if state, _ := s.State(); state != want.state || string(got) != want.calls {
			t.Errorf("%s: %s, %q", token, state, got)
		}
		if p := <-page; !strings.HasPrefix(p, "https://gitlab.example.com:8443/-/user_settings/personal_access_tokens?") {
			t.Errorf("page %q", p)
		}
	}
}

func TestEnvHost(t *testing.T) {
	cfg := testCfg(t)
	check := func(want string) {
		t.Helper()
		if got := EnvHost(cfg.Home); got != want {
			t.Errorf("EnvHost = %q, want %q", got, want)
		}
	}
	check("gitlab.com")
	write(t, filepath.Join(cfg.Home, configPath), "# host: no.example.com\nhost: gitlab.example.com:8443\nhosts:\n    other.example.com:\n        host: x\n")
	check("gitlab.example.com:8443")
	t.Setenv("GL_HOST", "gl.example.com")
	check("gl.example.com")
	t.Setenv("GITLAB_HOST", "https://git.example.com/")
	check("git.example.com")
	// Not gitlab.com, which this token is not for.
	t.Setenv("GITLAB_HOST", "http://git.example.com")
	check("")
}

// The sign-in to one server first renews the logins to the others, even when
// the page that asked is gone.
func TestRenewOthers(t *testing.T) {
	cfg := testCfg(t)
	write(t, filepath.Join(cfg.Home, configPath), "hosts:\n    a.example.com:\n        token: x\n    b.example.com:\n        token: x\n    c.example.com:\n        token: x\n")
	var asked []string
	cfg.Runner = func(ctx context.Context, _ string, args ...string) (string, string, int, error) {
		if ctx.Err() != nil {
			t.Error("stopped with the page")
		}
		asked = append(asked, args[len(args)-1])
		return "", "", 0, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	adapter.RenewOthers(ctx, New(cfg), "b.example.com")
	if strings.Join(asked, " ") != "a.example.com c.example.com" {
		t.Errorf("asked %q", asked)
	}
}

// No renewal may run once the sign-in has started.
func TestRenewOthersWithASlowServer(t *testing.T) {
	cfg := testCfg(t)
	write(t, filepath.Join(cfg.Home, configPath), "hosts:\n    a.example.com:\n        token: x\n    b.example.com:\n        token: x\n")
	synctest.Test(t, func(t *testing.T) {
		running, asked := false, 0
		cfg.Answers = func(context.Context, string) bool { return false }
		cfg.Runner = func(ctx context.Context, _ string, _ ...string) (string, string, int, error) {
			asked, running = asked+1, true
			<-ctx.Done()
			running = false
			return "", "", 1, nil
		}
		start := time.Now()
		adapter.RenewOthers(context.Background(), New(cfg), "c.example.com")
		if running || asked != 1 || time.Since(start) != common.PerHost {
			t.Errorf("running %v, asked %d, after %v", running, asked, time.Since(start))
		}
	})
}

// The logins of another machine come without its settings.
func TestMergeKeepsSettings(t *testing.T) {
	m := New(testCfg(t)).(adapter.FileMerger)
	const local = "editor: vim\n# servers\nhosts:\n    gitlab.com:\n        token: old\n\n# last\nhost: gitlab.com\n"
	const stored = "editor: nano\nhosts:\n    gitlab.com:\n        token: new\n    git.example.com:\n        token: other\nlast_update_check_timestamp: 2026\n"
	const want = "editor: vim\n# servers\nhosts:\n    gitlab.com:\n        token: new\n    git.example.com:\n        token: other\n# last\nhost: gitlab.com\n"
	if got := string(m.MergeFile(configPath, []byte(local), []byte(stored))); got != want {
		t.Errorf("got:\n%s", got)
	}
	if got := string(m.MergeFile(configPath, []byte("editor: vim"), []byte(stored))); got != "editor: vim\nhosts:\n    gitlab.com:\n        token: new\n    git.example.com:\n        token: other\n" {
		t.Errorf("without servers:\n%s", got)
	}
	if got := string(m.MergeFile(configPath, []byte(local), []byte("editor: nano\n"))); got != local {
		t.Errorf("nothing stored:\n%s", got)
	}
}
