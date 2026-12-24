// Package claude adapts Claude Code. Credentials live in
// ~/.claude/.credentials.json; ~/.claude.json is synced as a filtered copy
// holding only onboarding and account keys so project history never enters
// the store.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/source"
)

const (
	credentialsRel = ".claude/.credentials.json"
	settingsRel    = ".claude.json"

	statusTimeout = 10 * time.Second
)

// settingsKeep lists the ~/.claude.json keys that are synced: onboarding
// state (skips the first-run wizard) and account identity. Everything else,
// notably per-project history, stays local.
var settingsKeep = []string{
	"hasCompletedOnboarding",
	"oauthAccount",
	"userID",
	"installMethod",
	"autoUpdates",
	"theme",
}

type claudeAdapter struct {
	cfg common.Config
}

// New returns the claude adapter.
func New(cfg common.Config) adapter.Adapter {
	return &claudeAdapter{cfg: cfg.Complete()}
}

func (c *claudeAdapter) Name() string            { return "claude" }
func (c *claudeAdapter) Paths() []string         { return []string{credentialsRel, settingsRel} }
func (c *claudeAdapter) IdentityPaths() []string { return []string{credentialsRel} }

func (c *claudeAdapter) EnvAuth() []adapter.EnvAuthSpec {
	return []adapter.EnvAuthSpec{
		{Var: "CLAUDE_CODE_OAUTH_TOKEN", Kind: adapter.LongLivedToken},
		{Var: "ANTHROPIC_API_KEY", Kind: adapter.APIKey},
	}
}

func (c *claudeAdapter) EnvOverridesFiles() bool        { return true }
func (c *claudeAdapter) Refresh() adapter.RefreshPolicy { return adapter.RefreshRotating }

// codeDetector reads the sign-in URL and the paste prompt. The outcome comes
// from the exit code; the failure rule only makes the kiosk react sooner.
func codeDetector() adapter.Detector {
	return adapter.NewLineDetector(
		adapter.Rule{Pattern: regexp.MustCompile(`(?i)paste code`), Kind: adapter.EventPrompt, Once: true},
		adapter.Rule{Pattern: regexp.MustCompile(`(?i)^couldn't log in`), Kind: adapter.EventFailure, Once: true},
	)
}

// PrepareRemote marks cwd as trusted and Remote Control as allowed in
// ~/.claude.json, so that neither question, which need a terminal, stops an
// unattended `claude remote-control`. Call it only for an agent the user
// asked for: trust lets that folder's hooks and settings run, and Remote
// Control opens it to their claude.ai account. tools is the command of hauth's
// own MCP server for the agent of this folder; without one, an earlier one is
// taken away. An unreadable or corrupt settings file is left alone. The
// projects key stays local; FilterFile excludes it from the synced copy.
func PrepareRemote(home, cwd string, tools []string) error {
	if cwd == "" {
		return nil
	}
	path := filepath.Join(home, settingsRel)
	m := map[string]json.RawMessage{}
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &m) != nil {
			return nil
		}
	}
	projects := map[string]map[string]any{}
	if raw, ok := m["projects"]; ok {
		if json.Unmarshal(raw, &projects) != nil {
			return nil
		}
	}
	if projects[cwd] == nil {
		projects[cwd] = map[string]any{}
	}
	projects[cwd]["hasTrustDialogAccepted"] = true
	servers, _ := projects[cwd]["mcpServers"].(map[string]any)
	if len(tools) > 0 {
		if servers == nil {
			servers = map[string]any{}
		}
		servers["hauth"] = map[string]any{"type": "stdio", "command": tools[0], "args": tools[1:]}
		projects[cwd]["mcpServers"] = servers
	} else if servers != nil {
		delete(servers, "hauth")
	}
	raw, err := json.Marshal(projects)
	if err != nil {
		return err
	}
	m["projects"] = raw
	m["remoteDialogSeen"] = json.RawMessage("true")
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	// Claude reads this file at any time: replace it in one step. A symlink
	// (dotfiles) is followed so that it survives.
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	return common.WriteFile(path, append(data, '\n'), 0o600)
}

func (c *claudeAdapter) Methods() []adapter.Method {
	return []adapter.Method{
		{
			ID:      "paste_code",
			Title:   "Sign in with your browser",
			Argv:    []string{"claude", "auth", "login", "--claudeai"},
			Detect:  codeDetector,
			Input:   adapter.InputCode,
			Timeout: 15 * time.Minute,
		},
		{
			// Prints a one-year token for CLAUDE_CODE_OAUTH_TOKEN. Remote
			// Control refuses that token; it is for scripts only.
			ID:      "token",
			Title:   "Create a token for scripts",
			Argv:    []string{"claude", "setup-token"},
			Detect:  codeDetector,
			Input:   adapter.InputCode,
			Timeout: 15 * time.Minute,
		},
	}
}

// Probe asks the CLI, which answers from local state without a network
// call. The access token in the credentials file expires every few hours
// and is renewed by the CLI, so its expiry says nothing about the login.
func (c *claudeAdapter) Probe(ctx context.Context, cheap bool) (adapter.Status, error) {
	src, detail := source.Resolve(c, c.cfg.Home, c.cfg.StateDir)
	st := adapter.Status{Source: src, Detail: detail, Valid: adapter.ValidityUnknown, CheckedAt: time.Now()}
	if src == adapter.SourceNone {
		return st, nil
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	out, _, _, err := c.cfg.Run(ctx, "claude", "auth", "status")
	if err != nil {
		return st, nil
	}
	var f struct {
		LoggedIn       *bool     `json:"loggedIn"`
		Email          string    `json:"email"`
		LoginExpiresAt time.Time `json:"loginExpiresAt"`
	}
	if json.Unmarshal([]byte(out), &f) != nil || f.LoggedIn == nil {
		return st, nil
	}
	st.Account = f.Email
	st.LoginEndsAt = f.LoginExpiresAt
	st.Valid = adapter.ValidityInvalid
	if *f.LoggedIn && (f.LoginExpiresAt.IsZero() || f.LoginExpiresAt.After(time.Now())) {
		st.Valid = adapter.ValidityValid
	}
	return st, nil
}

// Logout signs out through the CLI, then removes what it left behind.
func (c *claudeAdapter) Logout(ctx context.Context, src adapter.Source) error {
	switch src {
	case adapter.SourceEnv:
		return common.EnvManagedError([]string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"})
	case adapter.SourceNone:
		return nil
	}
	_, _, _, _ = c.cfg.Run(ctx, "claude", "auth", "logout")
	if err := common.RemoveFiles(c.cfg.Home, []string{credentialsRel}); err != nil {
		return err
	}
	source.ClearRestored(c.cfg.StateDir, c.Name())
	return nil
}

// MergeFile keeps what these files hold beside the login: the projects and MCP
// servers of this machine in ~/.claude.json, its sign-ins to MCP servers in the
// other one. A ~/.claude.json that cannot be read is left alone: Claude may be
// writing it.
func (c *claudeAdapter) MergeFile(rel string, local, stored []byte) []byte {
	var here, from map[string]json.RawMessage
	if json.Unmarshal(stored, &from) != nil {
		return stored
	}
	if json.Unmarshal(local, &here) != nil || here == nil {
		if rel == settingsRel && len(bytes.TrimSpace(local)) > 0 {
			return local
		}
		return stored
	}
	out := maps.Clone(here)
	if rel == credentialsRel {
		out = maps.Clone(from)
		for k, v := range here {
			if ofMCP(k) {
				out[k] = v
			}
		}
	} else {
		for _, k := range settingsKeep {
			if v, ok := from[k]; ok {
				out[k] = v
			}
		}
	}
	if maps.EqualFunc(out, here, sameJSON) {
		return local
	}
	if maps.EqualFunc(out, from, sameJSON) {
		return stored
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return stored
	}
	return append(data, '\n')
}

// ofMCP reports whether a key of the credentials file is about MCP servers,
// not the login.
func ofMCP(key string) bool { return strings.HasPrefix(key, "mcp") }

// Identity is the login alone: Claude keeps its sign-ins to MCP servers in the
// same file.
func (c *claudeAdapter) Identity(_ string, content []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(content, &m) != nil {
		return content
	}
	maps.DeleteFunc(m, func(k string, _ json.RawMessage) bool { return ofMCP(k) })
	data, err := json.Marshal(m)
	if err != nil {
		return content
	}
	return data
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// FilterFile keeps only the allowlisted keys of ~/.claude.json. The credentials
// file passes through unchanged when it holds a login.
func (c *claudeAdapter) FilterFile(rel string, content []byte) ([]byte, bool) {
	if rel != settingsRel {
		return content, common.HoldsLogin(c.Identity(rel, content))
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(content, &m); err != nil {
		return nil, false
	}
	out := map[string]json.RawMessage{}
	for _, k := range settingsKeep {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, false
	}
	return append(data, '\n'), true
}
