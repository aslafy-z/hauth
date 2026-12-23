package gh

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
)

func testCfg(t *testing.T) common.Config {
	t.Helper()
	return common.Config{Home: t.TempDir(), StateDir: t.TempDir(), Answers: func(context.Context, string) bool { return true }}
}

func writeHosts(t *testing.T, home string) {
	t.Helper()
	dir := filepath.Join(home, ".config/gh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := "github.com:\n    user: octocat\n    oauth_token: gho_examplevalueexamplevalue\n    git_protocol: https\n"
	if err := os.WriteFile(filepath.Join(dir, "hosts.yml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDeviceDetector(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/gh-device.txt")
	if err != nil {
		t.Fatal(err)
	}
	a := New(testCfg(t))
	evs := common.ReplayTranscript(a.Methods()[0].Detect(), raw)
	var code, url, prompt, gitGate, success bool
	for _, e := range evs {
		switch e.Kind {
		case adapter.EventCode:
			code = e.Code == "90AB-CDEF"
		case adapter.EventURL:
			url = e.URL == "https://github.com/login/device"
		case adapter.EventPrompt:
			prompt = true
			if e.Respond == "\r" && regexp.MustCompile(`Authenticate Git`).MatchString(e.Prompt) {
				gitGate = true
			}
		case adapter.EventSuccess:
			success = true
		}
	}
	if !code || !url || !prompt || !gitGate || !success {
		t.Fatalf("code=%v url=%v prompt=%v gitGate=%v success=%v events=%+v", code, url, prompt, gitGate, success, evs)
	}
}

func TestCredentialHelperList(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/gh-credential-helper.txt")
	if err != nil {
		t.Fatal(err)
	}
	enters := 0
	for _, e := range common.ReplayTranscript(New(testCfg(t)).Methods()[0].Detect(), raw) {
		if e.Respond == "\r" {
			enters++
		}
	}
	if enters != 1 {
		t.Fatalf("answered %d times, want once", enters)
	}
}

func TestProbeCheap(t *testing.T) {
	cfg := testCfg(t)
	writeHosts(t, cfg.Home)
	st, err := New(cfg).Probe(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != adapter.SourceFileExternal {
		t.Fatalf("source = %v", st.Source)
	}
	if st.Account != "octocat" {
		t.Fatalf("account = %q", st.Account)
	}
	if st.Valid != adapter.ValidityUnknown {
		t.Fatalf("cheap probe must not decide validity, got %v", st.Valid)
	}
}

func TestProbeFull(t *testing.T) {
	cfg := testCfg(t)
	writeHosts(t, cfg.Home)
	cfg.Runner = func(ctx context.Context, name string, args ...string) (string, string, int, error) {
		out := "github.com\n  ✓ Logged in to github.com account octocat (keyring)\n"
		return "", out, 0, nil
	}
	st, err := New(cfg).Probe(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Valid != adapter.ValidityValid || st.Account != "octocat" {
		t.Fatalf("valid=%v account=%q", st.Valid, st.Account)
	}
}

func TestLogoutEnvManaged(t *testing.T) {
	err := New(testCfg(t)).Logout(context.Background(), adapter.SourceEnv)
	if err == nil {
		t.Fatal("env-managed logout must fail with an explanation")
	}
}

func TestLogoutRemovesFiles(t *testing.T) {
	cfg := testCfg(t)
	writeHosts(t, cfg.Home)
	cfg.Runner = func(ctx context.Context, name string, args ...string) (string, string, int, error) {
		return "", "", 0, nil
	}
	if err := New(cfg).Logout(context.Background(), adapter.SourceFileExternal); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Home, ".config/gh/hosts.yml")); !os.IsNotExist(err) {
		t.Fatal("hosts.yml still present after logout")
	}
}

func TestServerWithSettingsOnly(t *testing.T) {
	if got := Logins([]byte("ghe.example.com:\n    git_protocol: ssh\ngithub.com:\n    user: me\n")); len(got) != 1 || got[0].Host != "github.com" {
		t.Errorf("logins: %+v", got)
	}
}

// gh does not sign out of a server with several accounts without being told
// which one.
func TestLogoutHostWithSeveralAccounts(t *testing.T) {
	cfg := testCfg(t)
	writeHosts(t, cfg.Home)
	file := filepath.Join(cfg.Home, ".config/gh/hosts.yml")
	left := []string{"octocat", "hubot"}
	cfg.Runner = func(_ context.Context, _ string, args ...string) (string, string, int, error) {
		if len(left) > 1 && args[len(args)-2] != "--user" {
			return "", "unable to determine which account to log out of", 1, nil
		}
		left = left[1:]
		content := ""
		if len(left) > 0 {
			content = "github.com:\n    user: " + left[0] + "\n"
		}
		return "", "", 0, os.WriteFile(file, []byte(content), 0o600)
	}
	if err := New(cfg).(adapter.Hosted).LogoutHost(context.Background(), "github.com"); err != nil || len(left) != 0 {
		t.Errorf("%v, left %v", err, left)
	}
}
