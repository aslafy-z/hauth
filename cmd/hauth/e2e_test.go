package main

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/store/file"
	"github.com/aslafy-z/hauth/internal/syncer"
)

// TestLoginPushRestoreE2E drives the full product path with the fake
// harness: `hauth login` runs the CLI in a pty, detects URL and code, takes
// pasted input, pushes the result to a file store, and a second home
// restores it via `hauth store restore`.
func TestLoginPushRestoreE2E(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pty sessions are unix-only")
	}
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
	fakecli := filepath.Join(repoRoot, "testdata", "fakecli", "fakecli")
	if _, err := os.Stat(fakecli); err != nil {
		t.Fatalf("fakecli script missing: %v", err)
	}

	storeRoot := t.TempDir()
	homeA := t.TempDir()
	homeB := t.TempDir()
	t.Setenv("HAUTH_ENABLE_FAKE", "1")
	t.Setenv("HAUTH_FAKE_CLI", fakecli)
	t.Setenv("HAUTH_USER", "e2e-user")
	// The registry is process-global and setup() registers adapters against
	// the current home, so both phases must agree on it.
	t.Setenv("HOME", homeA)
	t.Setenv("XDG_STATE_HOME", filepath.Join(homeA, ".local", "state"))

	run := func(stdin string, args ...string) (string, error) {
		cmd := newRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}

	base := []string{"--store", "file", "--store-path", storeRoot, "--instance", "ws-a"}

	out, err := run("E2E-CODE\n", append([]string{"login", "fake"}, base...)...)
	if err != nil {
		t.Fatalf("login failed: %v\noutput:\n%s", err, out)
	}
	for _, want := range []string{"==> Open: https://", "==> Code:", "login succeeded", "credentials pushed to the store"} {
		if !strings.Contains(out, want) {
			t.Errorf("login output missing %q:\n%s", want, out)
		}
	}
	credsA := filepath.Join(homeA, ".config", "fakecli", "credentials.json")
	dataA, err := os.ReadFile(credsA)
	if err != nil {
		t.Fatalf("credentials not written in home A: %v", err)
	}
	if !strings.Contains(string(dataA), "E2E-CODE") {
		t.Errorf("pasted code did not reach the CLI: %s", dataA)
	}

	out, err = run("", append([]string{"store", "list"}, base...)...)
	if err != nil {
		t.Fatalf("store list failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "fake") {
		t.Errorf("store list missing fake harness:\n%s", out)
	}

	// Second workspace: same user, different instance and home.
	t.Setenv("HOME", homeB)
	t.Setenv("XDG_STATE_HOME", filepath.Join(homeB, ".local", "state"))
	// Re-register adapters against the new home.
	adapter.ResetRegistry()
	adaptersRegistered = false
	baseB := []string{"--store", "file", "--store-path", storeRoot, "--instance", "ws-b"}
	out, err = run("", append([]string{"store", "restore"}, baseB...)...)
	if err != nil {
		t.Fatalf("restore failed: %v\n%s", err, out)
	}
	dataB, err := os.ReadFile(filepath.Join(homeB, ".config", "fakecli", "credentials.json"))
	if err != nil {
		t.Fatalf("credentials not restored in home B: %v", err)
	}
	if string(dataB) != string(dataA) {
		t.Errorf("restored credentials differ from original")
	}

	out, err = run("", append([]string{"status"}, baseB...)...)
	if err != nil {
		t.Fatalf("status failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "fake") || !strings.Contains(out, "store") {
		t.Errorf("status does not show fake as store-managed:\n%s", out)
	}
}

// glab writes back at the end of a sign-in the other logins as it read them:
// those that another workspace renewed meanwhile stay renewed.
func TestLoginStoresTheNewOneOnly(t *testing.T) {
	for _, k := range []string{"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN"} {
		t.Setenv(k, "")
	}
	config := func(home string) string { return filepath.Join(home, ".config", "glab-cli", "config.yml") }
	write := func(home, token string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(config(home)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config(home), []byte("hosts:\n    gitlab.com:\n        token: "+token+"\n        user: me\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	storeRoot, here, other, bin := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(`#!/bin/sh
[ "$2" = login ] || exit 0
old=$(cat "$HOME/.config/glab-cli/config.yml")
echo started >"$HOME/started"
while [ ! -e "$HOME/go-on" ]; do sleep 0.05; done
printf '%s\n    git.example.com:\n        token: new\n        user: me\n' "$old" >"$HOME/.config/glab-cli/config.yml"
echo "Logged in as me"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", here)
	t.Setenv("XDG_STATE_HOME", filepath.Join(here, ".local", "state"))
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HAUTH_USER", "me")
	adapter.ResetRegistry()
	adaptersRegistered = false
	run := func(args ...string) (string, error) { return runIn(storeRoot, args...) }
	write(here, "old")
	if out, err := run("store", "adopt", "glab"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if out, err := run("login", "glab", "--host", "git.example.com"); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
	}()
	for range 200 {
		if _, err := os.Stat(filepath.Join(here, "started")); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The adapters are bound to one home: the other workspace is this one's
	// login, renewed, and stored from there.
	elsewhere := syncer.New(syncer.Config{Store: file.New(storeRoot), User: "me", Instance: "other", Home: other, StateDir: t.TempDir()})
	write(other, "renewed")
	if err := elsewhere.Adopt(context.Background(), "glab"); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(filepath.Join(here, "go-on"), nil, 0o600); err != nil {
		t.Error(err)
	}
	<-done
	data, err := os.ReadFile(config(here))
	if err != nil {
		t.Fatal(err)
	}
	got := common.HostLogins(data, "hosts", "token", nil)
	if len(got) != 2 || !strings.Contains(string(data), "token: renewed") || !strings.Contains(string(data), "token: new") {
		t.Errorf("here:\n%s", data)
	}
}

func runIn(storeRoot string, args ...string) (string, error) {
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(append(args, "--store", "file", "--store-path", storeRoot, "--instance", "here"))
	err := cmd.Execute()
	return out.String(), err
}

// gh keeps its token in the keyring where there is one: the sign-in worked, and
// there is nothing to store.
func TestLoginInTheKeyring(t *testing.T) {
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(k, "")
	}
	home, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
mkdir -p "$HOME/.config/gh"
printf 'github.com:\n    user: me\n    users:\n        me:\n' >"$HOME/.config/gh/hosts.yml"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HAUTH_USER", "me")
	adapter.ResetRegistry()
	adaptersRegistered = false
	root := t.TempDir()
	out, err := runIn(root, "login", "gh")
	if err != nil || !strings.Contains(out, "stays on this machine") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, err := runIn(root, "store", "list"); err != nil || strings.Contains(out, "gh") {
		t.Errorf("%v\n%s", err, out)
	}
}

// A token made for scripts is shown, and leaves the store and the login alone.
func TestTokenForScripts(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		t.Setenv(k, "")
	}
	home, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho sk-ant-oat01\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HAUTH_USER", "me")
	adapter.ResetRegistry()
	adaptersRegistered = false
	out, err := runIn(t.TempDir(), "login", "claude", "--method", "token")
	if err != nil || !strings.Contains(out, "sk-ant-oat01") || strings.Contains(out, "store") || strings.Contains(out, "this machine") {
		t.Errorf("%v\n%s", err, out)
	}
}

// `hauth store push --force` stores what is signed in, and passes over the rest.
func TestForcePush(t *testing.T) {
	home, storeRoot := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HAUTH_USER", "me")
	adapter.ResetRegistry()
	adaptersRegistered = false
	auth := filepath.Join(home, ".local", "share", "opencode", "auth.json")
	if err := os.MkdirAll(filepath.Dir(auth), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(auth, []byte(`{"openai":{"type":"api","key":"k"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runIn(storeRoot, "store", "push", "--force"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := runIn(storeRoot, "store", "list"); err != nil || !strings.Contains(out, "opencode") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, err := runIn(storeRoot, "store", "push", "gh", "--force"); err == nil {
		t.Errorf("nothing to store of gh, and no word of it:\n%s", out)
	}
}

// hauth logout signs out as the page does: of one server here and in the store.
func TestLogoutCommand(t *testing.T) {
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(k, "")
	}
	home, storeRoot, bin := t.TempDir(), t.TempDir(), t.TempDir()
	// Like the real one, which would also reach for the keyring of this machine.
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
[ "$1 $2 $3" = "auth logout --hostname" ] || exit 1
echo "$4" >>"$HOME/logouts"
[ "$4" = git.example.com ] && printf 'github.com:\n    oauth_token: a\n' >"$HOME/.config/gh/hosts.yml"
exit 0
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("PATH", bin)
	t.Setenv("HAUTH_USER", "me")
	adapter.ResetRegistry()
	adaptersRegistered = false
	run := func(args ...string) (string, error) { return runIn(storeRoot, args...) }
	refused := func(want string, args ...string) {
		t.Helper()
		if out, err := run(args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	stored := func() []string {
		t.Helper()
		b, _, err := file.New(storeRoot).Get(context.Background(), "me", "gh")
		if err != nil {
			return nil
		}
		return slices.Sorted(maps.Keys(b.Manifest.Logins))
	}

	refused("gh is not signed in", "logout", "gh")
	refused("sign out of which CLI", "logout")
	refused("no CLI is named", "logout", "nope")

	config := filepath.Join(home, ".config", "gh", "hosts.yml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("github.com:\n    oauth_token: a\ngit.example.com:\n    oauth_token: b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run("store", "adopt", "gh"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	refused("github.com, git.example.com: name one with --host", "logout", "gh")
	refused("not signed in to other.example.com", "logout", "gh", "--host", "other.example.com")
	if got := stored(); len(got) != 2 {
		t.Fatalf("stored %v", got)
	}
	if out, err := run("logout", "gh", "--host", "git.example.com"); err != nil || out != "signed out of git.example.com\n" {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := stored(); !slices.Equal(got, []string{"github.com"}) {
		t.Errorf("stored %v", got)
	}
	if out, err := run("logout", "gh"); err != nil || out != "signed out of gh\n" {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := stored(); got != nil {
		t.Errorf("still stored: %v", got)
	}
	if _, err := os.Stat(config); !os.IsNotExist(err) {
		t.Errorf("the file is still there: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(home, "logouts")); string(data) != "git.example.com\ngithub.com\n" {
		t.Errorf("gh was asked to sign out of %q", data)
	}
	t.Setenv("GH_TOKEN", "x")
	refused("environment", "logout", "gh")
}

// A sign-in to a CLI that is not there says how to get it.
func TestLoginWithoutTheCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HAUTH_USER", "me")
	adapter.ResetRegistry()
	adaptersRegistered = false
	if out, err := runIn(t.TempDir(), "login", "gh"); err == nil || !strings.Contains(err.Error(), "hauth install gh") {
		t.Errorf("%v\n%s", err, out)
	}
}
