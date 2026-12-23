// Package agy adapts the Antigravity CLI (1.6 and later, which has
// non-interactive `login` and `login --status` commands).
//
// Tokens land in the OS keyring when a D-Bus secret service is available;
// on headless hosts the CLI stores them in a token directory under its app
// data dir (~/.gemini/antigravity-cli).
package agy

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/source"
)

// tokensGlob is the CLI's file token storage, used when no keyring is
// available. Inferred from the CLI's cliFileTokenStorage internals; kept
// narrow on purpose so conversations, caches, and logs never sync.
const tokensGlob = ".gemini/antigravity-cli/tokens/**"

const statusTimeout = 20 * time.Second

type agyAdapter struct {
	cfg common.Config
}

// New returns the agy adapter.
func New(cfg common.Config) adapter.Adapter {
	return &agyAdapter{cfg: cfg.Complete()}
}

func (a *agyAdapter) Name() string            { return "agy" }
func (a *agyAdapter) Paths() []string         { return []string{tokensGlob} }
func (a *agyAdapter) IdentityPaths() []string { return a.Paths() }

// No documented env-var short-circuit.
func (a *agyAdapter) EnvAuth() []adapter.EnvAuthSpec { return nil }
func (a *agyAdapter) EnvOverridesFiles() bool        { return false }
func (a *agyAdapter) Refresh() adapter.RefreshPolicy { return adapter.RefreshStable }

func (a *agyAdapter) Methods() []adapter.Method {
	return []adapter.Method{
		{
			ID:    "paste_code",
			Title: "Browser on another device, paste the code",
			Argv:  []string{"agy", "login", "--no-browser"},
			Detect: func() adapter.Detector {
				return adapter.NewLineDetector(
					adapter.Rule{Pattern: regexp.MustCompile(`(?i)paste the authorization code`), Kind: adapter.EventPrompt, Once: true},
				)
			},
			Input:   adapter.InputCode,
			Timeout: 15 * time.Minute,
		},
	}
}

var reEmail = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)

func (a *agyAdapter) Probe(ctx context.Context, cheap bool) (adapter.Status, error) {
	src, detail := source.Resolve(a, a.cfg.Home, a.cfg.StateDir)
	st := adapter.Status{Source: src, Detail: detail, Valid: adapter.ValidityUnknown, CheckedAt: time.Now()}
	if cheap {
		return st, nil
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	stdout, stderr, code, err := a.cfg.Run(ctx, "agy", "login", "--status")
	if err != nil {
		return st, nil
	}
	switch code {
	case 0:
		st.Valid = adapter.ValidityValid
		st.Account = reEmail.FindString(stdout + stderr)
		if src == adapter.SourceNone {
			// Signed in with no credential files in view: the token lives
			// in the OS keyring, which hauth does not manage.
			st.Source = adapter.SourceFileExternal
			st.Detail = "credentials outside managed paths"
		}
	case 1:
		st.Valid = adapter.ValidityInvalid
	}
	return st, nil
}

// Logout removes the file token storage; keyring-held credentials cannot be
// removed from here.
func (a *agyAdapter) Logout(ctx context.Context, src adapter.Source) error {
	switch src {
	case adapter.SourceEnv:
		return common.EnvManagedError(nil)
	case adapter.SourceNone:
		return nil
	}
	tokensDir := filepath.Join(a.cfg.Home, ".gemini", "antigravity-cli", "tokens")
	if err := os.RemoveAll(tokensDir); err != nil {
		return err
	}
	source.ClearRestored(a.cfg.StateDir, a.Name())
	return nil
}
