// Package source resolves where a harness's current authentication comes
// from: env, file-external, store, or none. The resolution order and the
// "managed externally" semantics are the core of hauth's do-no-harm rule.
package source

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/bundle"
)

// StateDir returns the directory where hauth records what it restored.
func StateDir() string {
	if dir := os.Getenv("HAUTH_STATE_DIR"); dir != "" {
		return dir
	}
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "hauth")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "hauth-state")
	}
	return filepath.Join(home, ".local", "state", "hauth")
}

func restoredPath(stateDir, harness string) string {
	return filepath.Join(stateDir, harness+".restored.json")
}

// SaveRestored records the manifest hauth just restored (or pushed) for a
// harness. The agent calls this after every restore and after every push so
// the holder's own rotations keep resolving to SourceStore.
func SaveRestored(stateDir string, m bundle.Manifest) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := bundle.WriteFile(restoredPath(stateDir, m.Harness), data, 0o600); err != nil {
		return err
	}
	_ = os.Remove(signedOutPath(stateDir, m.Harness))
	return nil
}

func signedOutPath(stateDir, harness string) string {
	return filepath.Join(stateDir, harness+".signed-out")
}

// MarkSignedOut notes that the login went away here by another hand than
// hauth's, as with the sign-out of the CLI in a terminal.
func MarkSignedOut(stateDir, harness string) error {
	return bundle.WriteFile(signedOutPath(stateDir, harness), nil, 0o600)
}

// SignedOut reports whether MarkSignedOut is the last that happened.
func SignedOut(stateDir, harness string) bool {
	_, err := os.Lstat(signedOutPath(stateDir, harness))
	return err == nil
}

// LoadRestored returns the last restored manifest for harness, or ok=false.
func LoadRestored(stateDir, harness string) (bundle.Manifest, bool) {
	data, err := os.ReadFile(restoredPath(stateDir, harness))
	if err != nil {
		return bundle.Manifest{}, false
	}
	var m bundle.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return bundle.Manifest{}, false
	}
	return m, true
}

// ClearRestored forgets the restored record for harness (after logout or
// store deletion).
func ClearRestored(stateDir, harness string) {
	_ = os.Remove(restoredPath(stateDir, harness))
	_ = os.Remove(signedOutPath(stateDir, harness))
}

// holdLogin reports whether one of the files says who is signed in: many CLIs
// keep theirs after a logout, and a crash can leave an empty one.
func holdLogin(a adapter.Adapter, home string, rels []string) bool {
	if h, ok := a.(adapter.Hosted); ok {
		return len(h.Hosts()) > 0
	}
	filter, _ := a.(adapter.FileFilter)
	for _, rel := range rels {
		content, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(rel)))
		if err != nil {
			return true // not ours to replace
		}
		if len(bytes.TrimSpace(content)) == 0 {
			continue
		}
		if filter == nil {
			return true
		}
		if _, ok := filter.FilterFile(rel, content); ok {
			return true
		}
	}
	return false
}

// CutShort reports whether a login file is there and empty, as a full disk or a
// power cut leaves it. Nobody signed out.
func CutShort(a adapter.Adapter, home string) bool {
	rels, err := bundle.ExpandGlobs(home, a.IdentityPaths())
	if err != nil {
		return false
	}
	return slices.ContainsFunc(rels, func(rel string) bool {
		info, err := os.Stat(filepath.Join(home, filepath.FromSlash(rel)))
		return err == nil && info.Size() == 0
	})
}

// Resolve determines the Source for a harness. Order:
//
//  1. env: an env var the CLI honors is set (hauth did not put it there),
//  2. file-external: identity files hold a login but do not match what hauth
//     restored,
//  3. store: identity files match the restored manifest,
//  4. none.
func Resolve(a adapter.Adapter, home, stateDir string) (adapter.Source, string) {
	for _, spec := range a.EnvAuth() {
		if os.Getenv(spec.Var) != "" {
			return adapter.SourceEnv, "env " + spec.Var
		}
	}
	identity := a.IdentityPaths()
	local, err := bundle.ExpandGlobs(home, identity)
	if err != nil || len(local) == 0 {
		return adapter.SourceNone, "no credentials"
	}
	if !holdLogin(a, home, local) {
		return adapter.SourceNone, "no credentials"
	}
	if m, ok := LoadRestored(stateDir, a.Name()); ok {
		if m.IdentityMatchesLocal(home, identity, adapter.ReadIdentity(a)) {
			return adapter.SourceStore, "files match store bundle"
		}
	}
	return adapter.SourceFileExternal, "files present, not written by hauth"
}
