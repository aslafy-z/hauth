// Package file implements the store on a local directory. It exists for
// tests and for non-Coder use (a shared volume, a synced directory). Layout:
//
//	<root>/<user>/<harness>/{bundle.tar.gz, manifest.json, rev}
//
// A "deleted" takes their place after a Delete, with the last revision and
// manifest.
//
// The revision is a monotonically increasing integer serialized as a string.
// A per-harness flock serializes read-modify-write cycles between processes;
// CAS compares the rev file content against the caller's expectation.
package file

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/store"
)

const (
	bundleFile   = "bundle.tar.gz"
	manifestFile = "manifest.json"
	revFile      = "rev"
	lockFile     = ".lock"
	deletedFile  = "deleted"
	leaseFile    = "lease.json" // left by hauth 0.2.0
)

// Store is a file-backed store.Store.
type Store struct {
	root string
}

// New returns a store rooted at dir. The directory is created lazily.
func New(root string) *Store {
	return &Store{root: root}
}

// sanitize keeps user and harness names safe as single path components.
func sanitize(name string) string {
	if name == "" || name == "." || name == ".." {
		return "_"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

func (s *Store) harnessDir(user, harness string) string {
	return filepath.Join(s.root, sanitize(user), sanitize(harness))
}

// withLock runs fn while holding an exclusive lock on the harness directory.
func (s *Store) withLock(ctx context.Context, dir string, fn func() error) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		ok, err := tryLock(f)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("another hauth keeps the store locked: %w", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer funlock(f)
	return fn()
}

// readRev returns "" when nothing is stored.
func readRev(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, revFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read revision: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// deleted is what a Delete leaves.
type deleted struct {
	Rev  string          `json:"rev"`
	Last bundle.Manifest `json:"last"`
}

func readDeleted(dir string) (d deleted, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, deletedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return d, false, nil
	} else if err != nil {
		return d, false, fmt.Errorf("read what was deleted: %w", err)
	}
	_ = json.Unmarshal(data, &d)
	return d, true, nil
}

// writeFiles replaces files in the order given, once the content of all of them
// is on the disk.
func writeFiles(dir string, files ...file) error {
	for i := range files {
		tmp, err := os.CreateTemp(dir, ".tmp-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		files[i].tmp = tmp.Name()
		_, werr := tmp.Write(files[i].content)
		if err := errors.Join(werr, tmp.Chmod(0o600), tmp.Sync(), tmp.Close()); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := os.Rename(f.tmp, filepath.Join(dir, f.name)); err != nil {
			return err
		}
	}
	return nil
}

type file struct {
	name    string
	content []byte
	tmp     string
}

func (s *Store) Get(ctx context.Context, user, harness string) (bundle.Bundle, string, error) {
	dir := s.harnessDir(user, harness)
	var (
		b   bundle.Bundle
		rev string
	)
	err := s.withLock(ctx, dir, func() error {
		var err error
		if rev, err = readRev(dir); err != nil {
			return err
		}
		if rev == "" {
			d, ok, err := readDeleted(dir)
			if err != nil {
				return err
			}
			if ok {
				b.Manifest = d.Last
				return store.ErrDeleted
			}
			return store.ErrNotFound
		}
		manData, err := os.ReadFile(filepath.Join(dir, manifestFile))
		if err != nil {
			return fmt.Errorf("read manifest: %w", err)
		}
		if err := json.Unmarshal(manData, &b.Manifest); err != nil {
			return fmt.Errorf("decode manifest: %w", err)
		}
		b.Data, err = os.ReadFile(filepath.Join(dir, bundleFile))
		if err != nil {
			return fmt.Errorf("read bundle: %w", err)
		}
		return nil
	})
	if errors.Is(err, store.ErrDeleted) {
		return b, "", err
	}
	if err != nil {
		return bundle.Bundle{}, "", err
	}
	return b, rev, nil
}

func (s *Store) Put(ctx context.Context, user, harness string, b bundle.Bundle, expectRev string) (string, error) {
	dir := s.harnessDir(user, harness)
	var newRev string
	err := s.withLock(ctx, dir, func() error {
		cur, err := readRev(dir)
		if err != nil {
			return err
		}
		if cur != expectRev {
			return store.ErrCASConflict
		}
		// The numbers go on after a Delete: whoever read the one before it must
		// not take the next bundle for that one.
		last := cur
		if last == "" {
			d, _, err := readDeleted(dir)
			if err != nil {
				return err
			}
			last = d.Rev
		}
		n := 0
		if last != "" {
			var err error
			n, err = strconv.Atoi(last)
			if err != nil {
				return fmt.Errorf("corrupt revision %q: %w", last, err)
			}
		}
		newRev = strconv.Itoa(n + 1)
		manData, err := json.MarshalIndent(b.Manifest, "", "  ")
		if err != nil {
			return err
		}
		// Cut off between the first two, a write leaves a bundle that does not
		// open, until the next one.
		if err := writeFiles(dir, file{name: bundleFile, content: b.Data}, file{name: manifestFile, content: manData}, file{name: revFile, content: []byte(newRev)}); err != nil {
			return err
		}
		_ = os.Remove(filepath.Join(dir, deletedFile))
		return nil
	})
	if err != nil {
		return "", err
	}
	return newRev, nil
}

func (s *Store) List(ctx context.Context, user string) ([]store.Entry, error) {
	userDir := filepath.Join(s.root, sanitize(user))
	dirents, err := os.ReadDir(userDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []store.Entry
	for _, d := range dirents {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(userDir, d.Name())
		var e store.Entry
		err := s.withLock(ctx, dir, func() error {
			rev, err := readRev(dir)
			if err != nil {
				return err
			}
			if rev == "" {
				return store.ErrNotFound
			}
			var m bundle.Manifest
			manData, err := os.ReadFile(filepath.Join(dir, manifestFile))
			if err == nil {
				_ = json.Unmarshal(manData, &m)
			}
			harness := m.Harness
			if harness == "" {
				harness = d.Name()
			}
			e = store.Entry{
				Harness:   harness,
				Rev:       rev,
				UpdatedAt: m.CreatedAt,
				Instance:  m.Instance,
			}
			return nil
		})
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

func (s *Store) Delete(ctx context.Context, user, harness, expectRev string, last bundle.Manifest) error {
	dir := s.harnessDir(user, harness)
	return s.withLock(ctx, dir, func() error {
		rev, err := readRev(dir)
		if err != nil {
			return err
		}
		if rev != "" && expectRev != store.AnyRev && expectRev != rev {
			return store.ErrCASConflict
		}
		if rev != "" {
			data, err := json.MarshalIndent(deleted{Rev: rev, Last: last}, "", "  ")
			if err != nil {
				return err
			}
			if err := writeFiles(dir, file{name: deletedFile, content: data}); err != nil {
				return err
			}
		}
		// The revision goes first: without it, there is no bundle.
		var errs []error
		for _, name := range []string{revFile, manifestFile, bundleFile, leaseFile} {
			if err := os.Remove(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		if rev == "" {
			errs = append(errs, store.ErrNotFound)
		}
		return errors.Join(errs...)
	})
}
