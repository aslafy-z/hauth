// Package store defines the per-user credential store: a key-value of
// {harness -> bundle}. Backends implement compare-and-swap on a revision so
// concurrent workspaces cannot silently clobber each other.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aslafy-z/hauth/internal/bundle"
)

var (
	// ErrNotFound: no bundle stored for this user/harness.
	ErrNotFound = errors.New("store: entry not found")
	// ErrDeleted: the last bundle was deleted, and none was stored since. It is
	// an ErrNotFound.
	ErrDeleted = fmt.Errorf("%w: it was deleted", ErrNotFound)
	// ErrCASConflict: expectRev did not match the current revision.
	ErrCASConflict = errors.New("store: revision conflict")
)

// AnyRev is for a Delete whatever the revision is.
const AnyRev = "*"

// Entry summarizes one stored harness for listings.
type Entry struct {
	Harness   string    `json:"harness"`
	Rev       string    `json:"rev"`
	UpdatedAt time.Time `json:"updated_at"`
	Instance  string    `json:"instance"` // instance that wrote the bundle
}

// Store is implemented by each backend.
//
// Revisions are opaque strings. Put with expectRev "" requires that no entry
// exists yet; otherwise expectRev must equal the current revision or
// ErrCASConflict is returned.
type Store interface {
	// Get returns the stored bundle and its revision, or ErrNotFound. After a
	// Delete that is ErrDeleted, with a bundle that has only the manifest last.
	Get(ctx context.Context, user, harness string) (bundle.Bundle, string, error)

	// Put stores a bundle under CAS semantics and returns the new revision.
	Put(ctx context.Context, user, harness string, b bundle.Bundle, expectRev string) (string, error)

	// List returns entries for all harnesses stored for user.
	List(ctx context.Context, user string) ([]Entry, error)

	// Delete removes the bundle for user/harness and keeps last, under the CAS
	// semantics of Put, or returns ErrNotFound when there was no bundle.
	Delete(ctx context.Context, user, harness, expectRev string, last bundle.Manifest) error
}
