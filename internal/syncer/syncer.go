// Package syncer orchestrates restore, watch, and push between the local
// home directory and the store. It is the only place that combines the
// adapter registry, bundles, source detection, and leases.
//
// The push rules encode the "never adopt silently" decision: hauth pushes a
// harness only when a restored-state record exists for it locally (hauth
// itself logged in or restored earlier). Credentials that appeared by any
// other means stay file-external until an explicit Adopt.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/lease"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/store"
)

// Config wires a Syncer.
type Config struct {
	Store    store.Store
	User     string
	Instance string
	Home     string
	StateDir string
	// TTL is the lease duration; <= 0 means lease.DefaultTTL.
	TTL time.Duration
	// Debounce delays a push after a file event; <= 0 means 2s.
	Debounce time.Duration
	// Poll is how often the store is compared with the files here; <= 0 means
	// 30s.
	Poll time.Duration
	// Logf receives progress lines; nil discards them.
	Logf func(format string, args ...any)
}

// SyncStatus describes one harness's sync state for the kiosk and CLI.
type SyncStatus struct {
	Harness     string                `json:"harness"`
	Policy      adapter.RefreshPolicy `json:"-"`
	PolicyName  string                `json:"policy"`
	LeaseHolder string                `json:"lease_holder,omitempty"`
	WeHold      bool                  `json:"we_hold"`
	LastPush    time.Time             `json:"last_push,omitzero"`
	LastError   string                `json:"last_error,omitempty"`
}

type harnessState struct {
	lastPush time.Time
	lastErr  string
	paused   int
}

// Syncer implements the agent's store side.
type Syncer struct {
	cfg    Config
	leases *lease.Manager

	mu    sync.Mutex
	state map[string]*harnessState
}

// New builds a Syncer.
func New(cfg Config) *Syncer {
	if cfg.Debounce <= 0 {
		cfg.Debounce = 2 * time.Second
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 30 * time.Second
	}
	return &Syncer{
		cfg:    cfg,
		leases: lease.NewManager(cfg.Store, cfg.User, cfg.Instance, cfg.TTL),
		state:  map[string]*harnessState{},
	}
}

// Leases exposes the lease manager for callers that need holder decisions.
func (s *Syncer) Leases() *lease.Manager { return s.leases }

func (s *Syncer) logf(format string, args ...any) {
	if s.cfg.Logf != nil {
		s.cfg.Logf(format, args...)
	}
}

func (s *Syncer) hstate(harness string) *harnessState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.state[harness]
	if !ok {
		st = &harnessState{}
		s.state[harness] = st
	}
	return st
}

func (s *Syncer) recordErr(harness string, err error) {
	st := s.hstate(harness)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		st.lastErr = err.Error()
	} else {
		st.lastErr = ""
	}
}

func (s *Syncer) lastErr(harness string) string {
	st := s.hstate(harness)
	s.mu.Lock()
	defer s.mu.Unlock()
	return st.lastErr
}

func (s *Syncer) recordPush(harness string) {
	st := s.hstate(harness)
	s.mu.Lock()
	defer s.mu.Unlock()
	st.lastPush = time.Now()
	st.lastErr = ""
}

func filterFor(a adapter.Adapter) bundle.Filter {
	ff, ok := a.(adapter.FileFilter)
	if !ok {
		return nil
	}
	return func(rel string, content []byte) ([]byte, bool) {
		return ff.FilterFile(rel, content)
	}
}

func mergeFor(a adapter.Adapter) bundle.Merger {
	if m, ok := a.(adapter.FileMerger); ok {
		return m.MergeFile
	}
	return nil
}

// sameFiles reports whether two manifests describe identical content.
func sameFiles(a, b bundle.Manifest) bool {
	if len(a.Files) != len(b.Files) {
		return false
	}
	hashes := make(map[string]string, len(a.Files))
	for _, f := range a.Files {
		hashes[f.Path] = f.SHA256
	}
	for _, f := range b.Files {
		if hashes[f.Path] != f.SHA256 {
			return false
		}
	}
	return true
}

// RestoreAll restores every syncable harness that has a stored bundle and no
// externally managed local credentials. Per-harness failures are joined, not
// fatal for the rest.
func (s *Syncer) RestoreAll(ctx context.Context) error {
	return s.restoreAll(ctx, func(adapter.Adapter) bool { return true })
}

func (s *Syncer) restoreAll(ctx context.Context, wanted func(adapter.Adapter) bool) error {
	var errs []error
	for _, a := range adapter.All() {
		if a.Refresh() == adapter.RefreshNone || !wanted(a) {
			continue
		}
		if err := s.restoreOne(ctx, a); err != nil {
			s.recordErr(a.Name(), err)
			errs = append(errs, fmt.Errorf("%s: %w", a.Name(), err))
		}
	}
	return errors.Join(errs...)
}

func (s *Syncer) restoreOne(ctx context.Context, a adapter.Adapter) error {
	b, rev, _, err := s.cfg.Store.Get(ctx, s.cfg.User, a.Name())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !b.Manifest.HasLogin() {
		return nil // signed out in another workspace
	}
	if b.Manifest.IdentityMatchesLocal(s.cfg.Home, a.IdentityPaths(), adapter.ReadIdentity(a)) {
		// Local files already are the stored bundle; refresh the record so
		// they resolve as store-managed.
		return source.SaveRestored(s.cfg.StateDir, b.Manifest)
	}
	unlock, err := s.lockFiles(ctx, a)
	if err != nil {
		return err
	}
	defer unlock()
	src, detail := source.Resolve(a, s.cfg.Home, s.cfg.StateDir)
	switch src {
	case adapter.SourceEnv, adapter.SourceFileExternal:
		s.logf("restore %s: skipped, %s", a.Name(), detail)
		return nil
	}
	if err := s.keepSettings(a); err != nil {
		return err
	}
	if err := bundle.Unpack(b, s.cfg.Home, mergeFor(a)); err != nil {
		return fmt.Errorf("unpack rev %s: %w", rev, err)
	}
	if src == adapter.SourceStore {
		// Only what was stored before is here: a file that is not stored any
		// more was replaced by another.
		known, _ := source.LoadRestored(s.cfg.StateDir, a.Name())
		if err := bundle.RemoveOld(s.cfg.Home, known, b.Manifest); err != nil {
			return err
		}
	}
	if err := source.SaveRestored(s.cfg.StateDir, b.Manifest); err != nil {
		return err
	}
	s.logf("restore %s: rev %s from %s", a.Name(), rev, b.Manifest.Instance)
	return nil
}

// lockFiles keeps the files of a CLI that hauth itself calls from changing below
// such a call, which may write back what it read first.
func (s *Syncer) lockFiles(ctx context.Context, a adapter.Adapter) (unlock func(), err error) {
	if _, ok := a.(adapter.Hosted); !ok {
		return func() {}, nil
	}
	return common.LockCLI(ctx, s.cfg.Home, a.Name())
}

// Pause leaves the files of a CLI and what is stored of it apart until resume is
// called: a CLI that signs in may write back at the end what it read at the
// start. Adopt and AdoptHost still work.
func (s *Syncer) Pause(harness string) (resume func()) {
	st := s.hstate(harness)
	add := func(n int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		st.paused += n
	}
	add(1)
	return sync.OnceFunc(func() { add(-1) })
}

func (s *Syncer) paused(harness string) bool {
	st := s.hstate(harness)
	s.mu.Lock()
	defer s.mu.Unlock()
	return st.paused > 0
}

// Follow brings one harness and the store together, for what no file event
// told: a login that changed in another workspace is taken here, one that
// changed here while nobody looked is stored. It leaves a login that hauth
// does not manage, and one that was removed here.
func (s *Syncer) Follow(ctx context.Context, a adapter.Adapter) error {
	known, ok := source.LoadRestored(s.cfg.StateDir, a.Name())
	if !ok {
		return nil
	}
	b, _, _, err := s.cfg.Store.Get(ctx, s.cfg.User, a.Name())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	src, _ := source.Resolve(a, s.cfg.Home, s.cfg.StateDir)
	same := known.SameLogin(b.Manifest)
	switch {
	case src == adapter.SourceStore && !same:
		return s.restoreOne(ctx, a)
	case src == adapter.SourceFileExternal && same && s.settled(a):
		_, err := s.pushHarness(ctx, a.Name(), false)
		return err
	}
	return nil
}

// settled reports whether the CLI has finished writing its files.
func (s *Syncer) settled(a adapter.Adapter) bool {
	rels, err := bundle.ExpandGlobs(s.cfg.Home, a.IdentityPaths())
	if err != nil {
		return false
	}
	for _, rel := range rels {
		info, err := os.Stat(filepath.Join(s.cfg.Home, filepath.FromSlash(rel)))
		if err != nil || time.Since(info.ModTime()) < s.cfg.Debounce {
			return false
		}
	}
	return true
}

func (s *Syncer) followAll(ctx context.Context) {
	for _, a := range adapter.All() {
		if a.Refresh() == adapter.RefreshNone || s.paused(a.Name()) {
			continue
		}
		before := s.lastErr(a.Name())
		err := s.Follow(ctx, a)
		if ctx.Err() != nil {
			return
		}
		s.recordErr(a.Name(), err)
		if err != nil && err.Error() != before {
			s.logf("sync %s: %v", a.Name(), err)
		}
	}
}

// keepSettings copies a file that has settings and no login, as the CLIs that
// know several servers leave, before the stored one takes its place. The first
// copy stays: later files are hauth's own.
func (s *Syncer) keepSettings(a adapter.Adapter) error {
	if _, ok := a.(adapter.Hosted); !ok {
		return nil
	}
	if _, ok := source.LoadRestored(s.cfg.StateDir, a.Name()); ok {
		return nil
	}
	rels, err := bundle.ExpandGlobs(s.cfg.Home, a.IdentityPaths())
	if err != nil {
		return err
	}
	for _, rel := range rels {
		path := filepath.Join(s.cfg.Home, filepath.FromSlash(rel))
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(path+".before-hauth", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.Write(content)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// PushHarness packs and pushes one harness. force takes what is here whatever
// is stored and wherever it comes from (used by login and Adopt). It returns
// whether a push happened.
func (s *Syncer) PushHarness(ctx context.Context, harness string, force bool) (bool, error) {
	pushed, err := s.pushHarness(ctx, harness, force)
	if err != nil {
		s.recordErr(harness, err)
	}
	return pushed, err
}

func (s *Syncer) pushHarness(ctx context.Context, harness string, force bool) (bool, error) {
	a, ok := adapter.Get(harness)
	if !ok {
		return false, fmt.Errorf("no CLI is named %q", harness)
	}
	if a.Refresh() == adapter.RefreshNone {
		return false, nil
	}
	known, ok := source.LoadRestored(s.cfg.StateDir, harness)
	if !force {
		for _, spec := range a.EnvAuth() {
			if os.Getenv(spec.Var) != "" {
				return false, nil
			}
		}
		if !ok {
			// Never adopt external files implicitly.
			return false, nil
		}
	}
	b, err := bundle.Pack(s.cfg.Home, harness, s.cfg.Instance, a.Paths(), a.IdentityPaths(), filterFor(a), adapter.ReadIdentity(a))
	if err != nil {
		return false, err
	}
	if !b.Manifest.HasLogin() {
		if force {
			return false, fmt.Errorf("the files of %s hold no login to store", harness)
		}
		if src, _ := source.Resolve(a, s.cfg.Home, s.cfg.StateDir); src == adapter.SourceNone && !source.CutShort(a, s.cfg.Home) {
			return false, source.MarkSignedOut(s.cfg.StateDir, harness)
		}
		return false, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		cur, rev, _, err := s.cfg.Store.Get(ctx, s.cfg.User, harness)
		switch {
		case errors.Is(err, store.ErrDeleted) && !force:
			return false, nil // signed out in another workspace
		case errors.Is(err, store.ErrNotFound):
			rev = ""
		case err != nil:
			return false, err
		case sameFiles(cur.Manifest, b.Manifest):
			return false, source.SaveRestored(s.cfg.StateDir, cur.Manifest)
		case !force && !follows(a, known, b.Manifest, cur.Manifest):
			return false, nil
		}
		if _, err := s.cfg.Store.Put(ctx, s.cfg.User, harness, b, rev); err != nil {
			if errors.Is(err, store.ErrCASConflict) {
				continue
			}
			return false, err
		}
		if err := source.SaveRestored(s.cfg.StateDir, b.Manifest); err != nil {
			return true, err
		}
		s.recordPush(harness)
		s.logf("push %s: %d files", harness, len(b.Manifest.Files))
		return true, nil
	}
	return false, store.ErrCASConflict
}

// follows reports whether what is here may take the place of what is stored.
// It may when it comes from it. When another workspace stored another login
// meanwhile, that one is newer than what was known here, and nothing says which
// is the newest of two that both changed: only someone who signs in or adopts
// decides. Logins that never change by themselves are always someone's doing.
func follows(a adapter.Adapter, known, here, stored bundle.Manifest) bool {
	return known.SameLogin(stored) || !stored.HasLogin() ||
		a.Refresh() == adapter.RefreshStable && !here.SameLogin(known)
}

// Adopt explicitly takes file-external credentials into the store.
func (s *Syncer) Adopt(ctx context.Context, harness string) error {
	pushed, err := s.PushHarness(ctx, harness, true)
	if err != nil {
		return err
	}
	if !pushed {
		// Content already matched the store; PushHarness recorded it as
		// restored, which is exactly what adoption means here.
		s.logf("adopt %s: store already current", harness)
	}
	return nil
}

// AdoptHost is Adopt after a sign-in to one server, or a sign-out. The logins to
// the others are the stored ones when these changed since hauth last looked.
func (s *Syncer) AdoptHost(ctx context.Context, harness, host string) error {
	a, _ := adapter.Get(harness)
	if m, ok := a.(adapter.HostMerger); ok {
		if err := s.takeOthers(ctx, a, m, host); err != nil {
			return err
		}
	}
	return s.Adopt(ctx, harness)
}

func (s *Syncer) takeOthers(ctx context.Context, a adapter.Adapter, m adapter.HostMerger, host string) error {
	known, ok := source.LoadRestored(s.cfg.StateDir, a.Name())
	if !ok {
		return nil
	}
	b, _, _, err := s.cfg.Store.Get(ctx, s.cfg.User, a.Name())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if known.SameLogin(b.Manifest) {
		return nil
	}
	unlock, err := s.lockFiles(ctx, a)
	if err != nil {
		return err
	}
	defer unlock()
	return bundle.Unpack(b, s.cfg.Home, func(rel string, local, stored []byte) []byte {
		return m.MergeHosts(rel, local, stored, host)
	})
}

// DeleteHarness removes the stored bundle, forgets the local restored
// record, and releases any lease we hold. It returns store.ErrNotFound when
// nothing was stored.
func (s *Syncer) DeleteHarness(ctx context.Context, harness string) error {
	err := s.cfg.Store.Delete(ctx, s.cfg.User, harness)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	source.ClearRestored(s.cfg.StateDir, harness)
	return errors.Join(err, s.leases.Release(ctx, harness))
}

// Status summarizes all registered syncable harnesses.
func (s *Syncer) Status(ctx context.Context) []SyncStatus {
	var out []SyncStatus
	now := time.Now()
	for _, a := range adapter.All() {
		if a.Refresh() == adapter.RefreshNone {
			continue
		}
		st := s.hstate(a.Name())
		s.mu.Lock()
		item := SyncStatus{
			Harness:    a.Name(),
			Policy:     a.Refresh(),
			PolicyName: a.Refresh().String(),
			LastPush:   st.lastPush,
			LastError:  st.lastErr,
		}
		s.mu.Unlock()
		if _, _, l, err := s.cfg.Store.Get(ctx, s.cfg.User, a.Name()); err == nil && l.Live(now) {
			item.LeaseHolder = l.Holder
			item.WeHold = l.Holder == s.cfg.Instance
		}
		out = append(out, item)
	}
	return out
}
