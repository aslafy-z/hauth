// Package adapter defines the contract between hauth and each harness CLI.
//
// An adapter declares where a harness keeps credentials, which environment
// variables short-circuit its interactive login, how to run its browser-free
// login flows, and how to probe and revoke its authentication state. Adapters
// never talk to the store; orchestration lives in internal/agent.
package adapter

import (
	"context"
	"time"
)

// Source describes where a harness's current authentication comes from.
type Source int

const (
	// SourceNone means no authentication material was found.
	SourceNone Source = iota
	// SourceStore means local files match a bundle hauth restored.
	SourceStore
	// SourceFileExternal means credential files exist but were not written
	// by hauth (mounted secret, dotfiles, manual login).
	SourceFileExternal
	// SourceEnv means an environment variable honored by the CLI is set.
	// hauth did not put it there and cannot remove it.
	SourceEnv
)

func (s Source) String() string {
	switch s {
	case SourceStore:
		return "store"
	case SourceFileExternal:
		return "file-external"
	case SourceEnv:
		return "env"
	default:
		return "none"
	}
}

// Validity is the result of checking whether credentials still work. It is
// deliberately separate from Source: files can be present yet expired.
type Validity int

const (
	ValidityUnknown Validity = iota
	ValidityValid
	ValidityInvalid
)

func (v Validity) String() string {
	switch v {
	case ValidityValid:
		return "valid"
	case ValidityInvalid:
		return "invalid"
	default:
		return "unknown"
	}
}

// RefreshPolicy describes how a harness's credential files evolve over time
// and therefore how the store synchronizes them.
type RefreshPolicy int

const (
	// RefreshNone: nothing on disk to sync (env-injected tokens only).
	RefreshNone RefreshPolicy = iota
	// RefreshStable: files change only on explicit login/logout. Everyone
	// restores, last writer wins, push on content change.
	RefreshStable
	// RefreshRotating: the CLI rewrites tokens on its own, and the old
	// ones often no longer work. The workspaces follow whoever renewed last.
	RefreshRotating
)

func (r RefreshPolicy) String() string {
	switch r {
	case RefreshStable:
		return "stable"
	case RefreshRotating:
		return "rotating"
	default:
		return "none"
	}
}

// InputKind tells the kiosk what input widget a login method needs.
type InputKind int

const (
	InputNone InputKind = iota
	InputCode
	InputToken
	InputFreeText
)

func (k InputKind) String() string {
	switch k {
	case InputCode:
		return "code"
	case InputToken:
		return "token"
	case InputFreeText:
		return "free_text"
	default:
		return "none"
	}
}

// TokenKind classifies an env-var credential.
type TokenKind int

const (
	TokenUnknown TokenKind = iota
	// LongLivedToken is expected to work until revoked (PATs, setup tokens).
	LongLivedToken
	// APIKey is a provider API key rather than an OAuth credential.
	APIKey
)

// EnvAuthSpec names an environment variable that, when set, makes the CLI
// skip interactive login.
type EnvAuthSpec struct {
	Var  string
	Kind TokenKind
}

// Status is the resolved authentication state of one harness.
type Status struct {
	Source  Source
	Detail  string // e.g. "env GH_TOKEN", "files present", "store rev 12"
	Valid   Validity
	Account string // only if the CLI exposes it cheaply
	// Hosts are the servers signed in to, for a Hosted adapter.
	Hosts     []HostStatus
	CheckedAt time.Time
	// LoginEndsAt is when the provider ends this login however much it is
	// used, so someone must sign in again before then. Zero when the CLI
	// does not report it.
	LoginEndsAt time.Time
}

// Method is one way to log a harness in. Methods are ordered; the first is
// the default. Argv is executed in a pty by internal/session.
type Method struct {
	ID      string   // "device", "paste_code", "token", "external_auth"
	CLI     string   // whose login it is, as FindMethod returns it
	Site    string   // the server it signs in to, for a Hosted adapter
	Page    string   // what to open first, when the command does not say
	Title   string   // human label for the kiosk
	Links   []string // domains its links may lead to; none means any
	Argv    []string
	Env     map[string]string // BROWSER shim, TERM, forced-remote hints
	Unset   []string          // variables of hauth that the command must not see
	Cwd     string
	Detect  func() Detector // fresh detector per session; nil means URL-regex only
	Input   InputKind
	Timeout time.Duration
	// Idle makes Timeout count from the last thing typed or printed.
	Idle bool
	// Grace is how long a canceled command gets to clean up after a SIGTERM.
	// Without it, the command is killed at once.
	Grace time.Duration
	// Aside marks a command that signs in to nothing here, as one that prints a
	// token to use elsewhere.
	Aside bool
	// Untrusted commands get a terminal of their own: one that they share with a
	// shell lets them type into it.
	Untrusted bool
}

// Adapter is implemented once per harness CLI.
type Adapter interface {
	Name() string

	// Paths returns the credential material this adapter owns, as globs
	// relative to $HOME. These are the only paths bundled and restored.
	Paths() []string

	// IdentityPaths returns the subset of Paths whose hashes participate in
	// source detection. Files outside this subset (onboarding flags, UI
	// state the CLI rewrites on its own) never flip a harness from "store"
	// to "file-external" on their own.
	IdentityPaths() []string

	// EnvAuth lists env vars that make the CLI skip interactive login,
	// most specific first.
	EnvAuth() []EnvAuthSpec

	// EnvOverridesFiles reports whether a set env var beats credential
	// files for this CLI. When true, "log in anyway" is pointless while
	// the env var is set and the kiosk hides it.
	EnvOverridesFiles() bool

	Methods() []Method

	// Probe resolves the current Status. With cheap=true it must not make
	// a network call; validity may come back ValidityUnknown.
	Probe(ctx context.Context, cheap bool) (Status, error)

	Refresh() RefreshPolicy

	// Logout revokes and removes credentials appropriate for the given
	// source. It must attempt CLI-native logout first (provider-side
	// revocation needs the token to still be readable), then remove files.
	// Store cleanup is the caller's job.
	Logout(ctx context.Context, src Source) error
}

// FileFilter is optionally implemented by adapters whose files must be
// filtered before entering a bundle (e.g. ~/.claude.json keeps onboarding
// and account keys, drops project history). Returning ok=false excludes the
// file from the bundle entirely.
type FileFilter interface {
	FilterFile(rel string, content []byte) (out []byte, ok bool)
}

// FileMerger is optionally implemented by adapters that filter a file: it puts
// what a bundle holds of it into the one that is here.
type FileMerger interface {
	MergeFile(rel string, local, stored []byte) []byte
}

// LoginReader is optionally implemented by adapters whose identity files hold
// several logins, or a login beside other things. Without it, the identity files
// together are one login.
type LoginReader interface {
	// Logins returns what a file says of each login, by server or provider, or
	// under "" when the CLI has only one. There is none when nobody is signed
	// in, whatever the CLI leaves in the file.
	Logins(rel string, content []byte) map[string]string

	// SetLogins returns content with the named logins as from has them, and
	// without those that it does not have.
	SetLogins(rel string, content, from []byte, names []string) []byte
}

// InKeyring is what LoginReader says of a login whose token is in the keyring of
// this machine: it cannot be stored, nor replaced by a stored one.
const InKeyring = "in the keyring"

// Env returns the ordered env var names from EnvAuth.
func EnvVars(a Adapter) []string {
	specs := a.EnvAuth()
	vars := make([]string, 0, len(specs))
	for _, s := range specs {
		vars = append(vars, s.Var)
	}
	return vars
}
