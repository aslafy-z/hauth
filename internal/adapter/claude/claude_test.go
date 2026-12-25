package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/store/file"
	"github.com/aslafy-z/hauth/internal/syncer"
)

func testCfg(t *testing.T) common.Config {
	t.Helper()
	return common.Config{Home: t.TempDir(), StateDir: t.TempDir()}
}

func writeCreds(t *testing.T, home string, expiresAt time.Time) {
	t.Helper()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-example","expiresAt":%d}}`, expiresAt.UnixMilli())
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsFilter(t *testing.T) {
	in := map[string]any{
		"hasCompletedOnboarding": true,
		"oauthAccount":           map[string]any{"emailAddress": "user@example.com"},
		"userID":                 "u-123",
		"theme":                  "dark",
		"projects":               map[string]any{"/home/user/secret-project": map[string]any{"history": []string{"prompt"}}},
		"tipsHistory":            map[string]any{"tip": 1},
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	a := New(testCfg(t)).(adapter.FileFilter)
	out, ok := a.FilterFile(".claude.json", data)
	if !ok {
		t.Fatal("settings file excluded entirely")
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"hasCompletedOnboarding", "oauthAccount", "userID", "theme"} {
		if _, ok := got[k]; !ok {
			t.Errorf("key %s dropped", k)
		}
	}
	for _, k := range []string{"projects", "tipsHistory"} {
		if _, ok := got[k]; ok {
			t.Errorf("key %s must not be synced", k)
		}
	}
}

func TestPrepareRemoteSeedsSettings(t *testing.T) {
	home := t.TempDir()
	existing := `{"hasCompletedOnboarding":true,"projects":{"/other":{"history":["x"]}}}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareRemote(home, "/work/dir", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		HasCompletedOnboarding bool                      `json:"hasCompletedOnboarding"`
		RemoteDialogSeen       bool                      `json:"remoteDialogSeen"`
		Projects               map[string]map[string]any `json:"projects"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !got.HasCompletedOnboarding {
		t.Error("existing top-level key lost")
	}
	if !got.RemoteDialogSeen {
		t.Error("Remote Control not allowed")
	}
	if got.Projects["/other"] == nil {
		t.Error("existing project entry lost")
	}
	if v, _ := got.Projects["/work/dir"]["hasTrustDialogAccepted"].(bool); !v {
		t.Errorf("cwd not trusted: %v", got.Projects)
	}
}

func TestPrepareRemoteCreatesSettings(t *testing.T) {
	home := t.TempDir()
	if err := PrepareRemote(home, "/work/dir", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(data) {
		t.Fatalf("invalid json: %s", data)
	}
}

func TestPrepareRemoteLeavesCorruptFileAlone(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareRemote(home, "/work/dir", nil); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	if string(data) != "{oops" {
		t.Fatalf("corrupt file rewritten: %s", data)
	}
}

func TestFilterPassesCredentialsThrough(t *testing.T) {
	a := New(testCfg(t)).(adapter.FileFilter)
	in := []byte(`{"mcpOAuth":{"a":1},"claudeAiOauth":{"accessToken":"x"}}`)
	out, ok := a.FilterFile(".claude/.credentials.json", in)
	if !ok || string(out) != string(in) {
		t.Fatal("credentials file must pass through unchanged")
	}
	for _, in := range []string{"", "{", "{}", `{"claudeAiOauth":{}}`, `{"claudeAiOauth":{"accessToken":"","expiresAt":0},"mcpOAuth":{"a":1}}`, `{"pluginSecrets":{"a":1}}`} {
		if got := New(testCfg(t)).(adapter.LoginReader).Logins(credentialsRel, []byte(in)); len(got) > 0 {
			t.Errorf("%s holds no login", in)
		}
	}
}

func statusRunner(t *testing.T, out string, code int) common.Runner {
	t.Helper()
	return func(_ context.Context, name string, args ...string) (string, string, int, error) {
		if got := strings.Join(append([]string{name}, args...), " "); got != "claude auth status" {
			t.Errorf("unexpected command %q", got)
		}
		return out, "", code, nil
	}
}

func TestAuthLoginDetector(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/claude-auth-login.txt")
	if err != nil {
		t.Fatal(err)
	}
	m := New(testCfg(t)).Methods()[0]
	if got := strings.Join(m.Argv, " "); got != "claude auth login --claudeai" {
		t.Fatalf("default login = %q", got)
	}
	var url, prompt, refused, failure bool
	for _, e := range common.ReplayTranscript(m.Detect(), raw) {
		switch e.Kind {
		case adapter.EventURL:
			url = strings.HasPrefix(e.URL, "https://claude.ai/oauth/authorize")
		case adapter.EventPrompt:
			prompt = true
		case adapter.EventRefused:
			refused = strings.Contains(e.Prompt, "including the #")
		case adapter.EventFailure:
			failure = true
		}
	}
	if !url || !prompt || !refused || !failure {
		t.Fatalf("url=%v prompt=%v refused=%v failure=%v", url, prompt, refused, failure)
	}
}

// The access token expires every few hours and the CLI renews it, so only
// the CLI's own answer says whether the login still works.
func TestProbeUsesLoginEndNotAccessTokenExpiry(t *testing.T) {
	cfg := testCfg(t)
	writeCreds(t, cfg.Home, time.Now().Add(-time.Hour))
	cfg.Runner = statusRunner(t, `{"loggedIn":true,"authMethod":"claude.ai","email":"user@example.com","loginExpiresAt":"2099-01-02T03:04:05.000Z"}`, 0)
	st, err := New(cfg).Probe(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Valid != adapter.ValidityValid || st.Account != "user@example.com" {
		t.Fatalf("valid=%v account=%q", st.Valid, st.Account)
	}
	if want := time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC); !st.LoginEndsAt.Equal(want) {
		t.Fatalf("login ends at %v, want %v", st.LoginEndsAt, want)
	}
}

func TestProbeLoggedOut(t *testing.T) {
	cfg := testCfg(t)
	writeCreds(t, cfg.Home, time.Now().Add(time.Hour))
	cfg.Runner = statusRunner(t, `{"loggedIn":false,"authMethod":"none","loginExpiresAt":null}`, 1)
	st, err := New(cfg).Probe(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Valid != adapter.ValidityInvalid {
		t.Fatalf("valid=%v", st.Valid)
	}
}

func TestProbeUnreadableStatusIsUnknown(t *testing.T) {
	cfg := testCfg(t)
	writeCreds(t, cfg.Home, time.Now().Add(time.Hour))
	cfg.Runner = statusRunner(t, "error: unknown command 'auth'", 1)
	st, err := New(cfg).Probe(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Valid != adapter.ValidityUnknown {
		t.Fatalf("valid=%v", st.Valid)
	}
}

// A login that comes from the store leaves the settings of this machine.
func TestRestoreKeepsLocalSettings(t *testing.T) {
	ctx := context.Background()
	write := func(home, rel, content string) {
		t.Helper()
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st := file.New(t.TempDir())
	syncOf := func(cfg common.Config, name string) *syncer.Syncer {
		return syncer.New(syncer.Config{Store: st, User: "alice", Instance: name, Home: cfg.Home, StateDir: cfg.StateDir})
	}
	one, two := testCfg(t), testCfg(t)
	adapter.Register(New(one))
	write(one.Home, credentialsRel, `{"claudeAiOauth":{"accessToken":"one"}}`)
	write(one.Home, settingsRel, `{"hasCompletedOnboarding":true,"userID":"one","projects":{"/one":{}}}`)
	if err := syncOf(one, "one").Adopt(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	write(two.Home, settingsRel, `{"userID":"old","theme":"dark","mcpServers":{"mine":{}},"projects":{"/two":{"hasTrustDialogAccepted":true}}}`)
	if err := syncOf(two, "two").RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(two.Home, settingsRel))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"hasCompletedOnboarding": true, "userID": "one", "theme": "dark",
		"mcpServers": map[string]any{"mine": map[string]any{}},
		"projects":   map[string]any{"/two": map[string]any{"hasTrustDialogAccepted": true}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// The login is replaced, the sign-ins to MCP servers of each stay.
	write(two.Home, credentialsRel, `{"mcpOAuth":{"two":1},"claudeAiOauth":{"accessToken":"one"}}`)
	write(one.Home, credentialsRel, `{"mcpOAuth":{"one":1},"claudeAiOauth":{"accessToken":"renewed"}}`)
	if err := syncOf(one, "one").Adopt(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	if err := syncOf(two, "two").RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(two.Home, credentialsRel)); !strings.Contains(string(data), "renewed") || !strings.Contains(string(data), `"two"`) || strings.Contains(string(data), `"one"`) {
		t.Errorf("credentials: %s", data)
	}
	if src, _ := source.Resolve(New(two), two.Home, two.StateDir); src != adapter.SourceStore {
		t.Errorf("source %v", src)
	}

	// Nobody signed out where the file ends in the middle.
	whole, _ := os.ReadFile(filepath.Join(two.Home, credentialsRel))
	write(two.Home, credentialsRel, string(whole[:len(whole)/2]))
	if _, err := syncOf(two, "two").PushHarness(ctx, "claude", false); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(two.Home, credentialsRel)); !strings.Contains(string(data), "renewed") {
		t.Errorf("cut short: %s", data)
	}

	// Half written settings are left alone, empty ones filled.
	m := New(two).(adapter.FileMerger)
	if got := m.MergeFile(settingsRel, []byte(`{"projects":`), []byte(`{"userID":"x"}`)); string(got) != `{"projects":` {
		t.Errorf("half written: %s", got)
	}
	// With nothing to keep, the bytes are the stored ones.
	const stored = `{"claudeAiOauth":{"accessToken":"2"}}`
	if got := New(two).(adapter.LoginReader).SetLogins(credentialsRel, []byte(`{"claudeAiOauth":{"accessToken":"1"}}`), []byte(stored), []string{""}); string(got) != stored {
		t.Errorf("rewritten: %s", got)
	}
	write(two.Home, settingsRel, "")
	if err := os.Remove(filepath.Join(two.Home, credentialsRel)); err != nil {
		t.Fatal(err)
	}
	if err := syncOf(two, "two").RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(two.Home, settingsRel)); !strings.Contains(string(data), "hasCompletedOnboarding") {
		t.Errorf("settings: %q", data)
	}
}
