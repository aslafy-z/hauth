// Package source resolves where a harness's current authentication comes
// from: env, file-external, store, or none. The resolution order and the
// "managed externally" semantics are the core of hauth's do-no-harm rule.
package source

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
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

// Record is what hauth knows of the files of a CLI that it manages here.
type Record struct {
	// Manifest describes the last bundle taken or stored. Its Logins are those
	// that were last the same here and in the store.
	bundle.Manifest
	// Replaced has those of Past whose place a stored one took here.
	Replaced map[string][]string `json:"replaced,omitempty"`
	// Sent has the logins that a sync was about to store, as in Logins, with ""
	// for one it took out. It is there until that sync has ended: what of it is
	// stored came from here.
	Sent map[string]string `json:"sent,omitempty"`
	// Leaving names the logins that hauth signs out of here, until the store has
	// heard of it.
	Leaving []string `json:"leaving,omitempty"`
}

// SaveRestored records what a sync leaves.
func SaveRestored(stateDir string, r Record) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return bundle.WriteFile(restoredPath(stateDir, r.Harness), data, 0o600)
}

func signedOutPath(stateDir, harness string) string {
	return filepath.Join(stateDir, harness+".signed-out")
}

// MarkSignedOut notes that the login went away here by another hand than
// hauth's, as with the sign-out of the CLI in a terminal.
func MarkSignedOut(stateDir, harness string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	return bundle.WriteFile(signedOutPath(stateDir, harness), nil, 0o600)
}

// ClearSignedOut forgets the mark: someone signed in.
func ClearSignedOut(stateDir, harness string) { _ = os.Remove(signedOutPath(stateDir, harness)) }

// SignedOut reports whether MarkSignedOut is the last that happened.
func SignedOut(stateDir, harness string) bool {
	_, err := os.Lstat(signedOutPath(stateDir, harness))
	return err == nil
}

// LoadRestored returns the record of harness, or ok=false when hauth does not
// manage it here.
func LoadRestored(stateDir, harness string) (Record, bool) {
	data, err := os.ReadFile(restoredPath(stateDir, harness))
	if err != nil {
		return Record{}, false
	}
	var m Record
	if err := json.Unmarshal(data, &m); err != nil {
		return Record{}, false
	}
	return m, true
}

// ClearRestored forgets the restored record for harness (after logout or
// store deletion).
func ClearRestored(stateDir, harness string) {
	_ = os.Remove(restoredPath(stateDir, harness))
	ClearSignedOut(stateDir, harness)
}

// Logins returns the hash of each login that some files hold.
func Logins(a adapter.Adapter, files map[string][]byte) map[string]string {
	out := map[string]string{}
	reader, _ := a.(adapter.LoginReader)
	var whole []byte
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		content := files[rel]
		switch {
		case !bundle.MatchesPattern(rel, a.IdentityPaths()):
		case reader != nil:
			for name, said := range reader.Logins(rel, content) {
				if said != adapter.InKeyring {
					said = bundle.Hash([]byte(name + "\n" + said))
				}
				out[name] = said
			}
		case len(bytes.TrimSpace(content)) > 0:
			whole = fmt.Appendf(whole, "%s\n%d\n%s", rel, len(content), content)
		}
	}
	if whole != nil {
		out[""] = bundle.Hash(whole)
	}
	return out
}

// LocalLogins returns the hash of each login that is here.
func LocalLogins(a adapter.Adapter, home string) (map[string]string, error) {
	files, err := bundle.Read(home, a.IdentityPaths())
	if err != nil {
		return nil, err
	}
	return Logins(a, files), nil
}

// Matches reports whether the login files here are those of a manifest.
func Matches(a adapter.Adapter, home string, m bundle.Manifest) bool {
	files, err := bundle.Read(home, a.IdentityPaths())
	if err != nil {
		return false
	}
	for _, f := range m.Files {
		if !f.Identity {
			continue
		}
		if content, ok := files[f.Path]; !ok || bundle.Hash(content) != f.SHA256 {
			return false
		}
		delete(files, f.Path)
	}
	return len(files) == 0
}

// managed reports whether every login here is as hauth left it.
func managed(a adapter.Adapter, home string, r Record, here map[string]string) bool {
	if r.Logins == nil { // by hauth 0.2.0
		return Matches(a, home, r.Manifest)
	}
	for name, hash := range here {
		// One that others signed out of stays here for a while.
		if r.Logins[name] != hash || slices.Contains(r.Past[name], hash) {
			return false
		}
	}
	return true
}

// Ours reports whether the login to host that is here is as hauth left it.
func Ours(a adapter.Adapter, home, stateDir, host string) bool {
	r, ok := LoadRestored(stateDir, a.Name())
	if !ok {
		return false
	}
	here, err := LocalLogins(a, home)
	if err != nil || here[host] == "" {
		return false
	}
	return managed(a, home, r, map[string]string{host: here[host]})
}

// CutShort reports whether a login file ends too early, as a full disk or a
// power cut leaves it. Nobody signed out.
func CutShort(a adapter.Adapter, home string) bool {
	files, err := bundle.Read(home, a.IdentityPaths())
	if err != nil {
		return false
	}
	for _, content := range files {
		text := bytes.TrimSpace(content)
		if len(text) == 0 || text[0] == '{' && !json.Valid(text) {
			return true
		}
	}
	return false
}

// Resolve determines the Source for a harness. Order:
//
//  1. env: an env var the CLI honors is set (hauth did not put it there),
//  2. file-external: there is a login that hauth did not restore or store,
//  3. store: all of them are in the record of hauth,
//  4. none.
func Resolve(a adapter.Adapter, home, stateDir string) (adapter.Source, string) {
	for _, spec := range a.EnvAuth() {
		if os.Getenv(spec.Var) != "" {
			return adapter.SourceEnv, "env " + spec.Var
		}
	}
	here, err := LocalLogins(a, home)
	if err != nil {
		return adapter.SourceFileExternal, "files that cannot be read" // not ours to replace
	}
	if len(here) == 0 {
		return adapter.SourceNone, "no credentials"
	}
	if r, ok := LoadRestored(stateDir, a.Name()); ok && managed(a, home, r, here) {
		return adapter.SourceStore, "files match store bundle"
	}
	return adapter.SourceFileExternal, "files present, not written by hauth"
}
