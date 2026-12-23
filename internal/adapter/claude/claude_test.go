package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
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
	in := []byte(`{"claudeAiOauth":{}}`)
	out, ok := a.FilterFile(".claude/.credentials.json", in)
	if !ok || string(out) != string(in) {
		t.Fatal("credentials file must pass through unchanged")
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
	var url, prompt, failure bool
	for _, e := range common.ReplayTranscript(m.Detect(), raw) {
		switch e.Kind {
		case adapter.EventURL:
			url = strings.HasPrefix(e.URL, "https://claude.ai/oauth/authorize")
		case adapter.EventPrompt:
			prompt = true
		case adapter.EventFailure:
			failure = true
		}
	}
	if !url || !prompt || !failure {
		t.Fatalf("url=%v prompt=%v failure=%v", url, prompt, failure)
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
