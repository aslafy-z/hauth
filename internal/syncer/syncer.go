// Package syncer orchestrates restore, watch, and push between the local
// home directory and the store. It is the only place that combines the
// adapter registry, bundles, and source detection.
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
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/bundle"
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
	// Debounce delays a push after a file event; <= 0 means 2s.
	Debounce time.Duration
	// Poll is how often the store is compared with the files here; <= 0 means
	// 30s.
	Poll time.Duration
	// Logf receives progress lines; nil discards them.
	Logf func(format string, args ...any)
}

type harnessState struct {
	lastErr string
	paused  int
	busy    chan struct{} // holds one: a sync runs
}

// Syncer implements the agent's store side.
type Syncer struct {
	cfg Config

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
		cfg:   cfg,
		state: map[string]*harnessState{},
	}
}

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
		st = &harnessState{busy: make(chan struct{}, 1)}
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

// take waits for the sync of a harness that runs, if any, and keeps others from
// starting.
func (s *Syncer) take(ctx context.Context, harness string) (free func(), err error) {
	st := s.hstate(harness)
	select {
	case st.busy <- struct{}{}:
		return func() { <-st.busy }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("another sync of %s does not end: %w", harness, ctx.Err())
	}
}

func (s *Syncer) paused(harness string) bool {
	st := s.hstate(harness)
	s.mu.Lock()
	defer s.mu.Unlock()
	return st.paused > 0
}

// RestoreAll brings every stored login here that is not, whatever took it away,
// except in the place of one that is not from hauth. Per-harness failures are
// joined, not fatal for the rest.
func (s *Syncer) RestoreAll(ctx context.Context) error {
	var errs []error
	for _, a := range adapter.All() {
		if _, err := s.sync(ctx, a, how{restore: true}); err != nil {
			s.recordErr(a.Name(), err)
			errs = append(errs, fmt.Errorf("%s: %w", a.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// Follow brings one harness and the store together, for what no file event
// told: a login that changed in another workspace is taken here, one that
// changed here while nobody looked is stored.
func (s *Syncer) Follow(ctx context.Context, a adapter.Adapter) error {
	_, err := s.sync(ctx, a, how{settled: true})
	return err
}

func (s *Syncer) syncAll(ctx context.Context, h how) {
	for _, a := range adapter.All() {
		before := s.lastErr(a.Name())
		_, err := s.sync(ctx, a, h)
		if ctx.Err() != nil {
			return
		}
		s.recordErr(a.Name(), err)
		if err != nil && err.Error() != before {
			s.logf("sync %s: %v", a.Name(), err)
		}
	}
}

// PushHarness stores what changed here of one harness, its settings included.
// force is Adopt. It returns whether a push happened.
func (s *Syncer) PushHarness(ctx context.Context, harness string, force bool) (bool, error) {
	h := how{settings: true}
	if force {
		h.mine = func(_, hash string) bool { return hash != "" }
	}
	return s.decide(ctx, harness, h)
}

// decide is sync by name, for what someone asked.
func (s *Syncer) decide(ctx context.Context, harness string, h how) (bool, error) {
	a, ok := adapter.Get(harness)
	if !ok {
		return false, fmt.Errorf("no CLI is named %q", harness)
	}
	pushed, err := s.sync(ctx, a, h)
	if errors.Is(err, ErrNoLogin) {
		return false, fmt.Errorf("%s: %w", harness, err)
	}
	if err != nil {
		s.recordErr(harness, err)
	}
	return pushed, err
}

// Adopt stores all logins that are here, wherever they come from. The stored
// ones to other servers stay, and come here.
func (s *Syncer) Adopt(ctx context.Context, harness string) error {
	_, err := s.PushHarness(ctx, harness, true)
	return err
}

// SignedOut takes a login out of the store after the sign-out of one server. If
// the store does not answer, that is done as soon as it does.
func (s *Syncer) SignedOut(ctx context.Context, harness, host string) error {
	if a, ok := adapter.Get(harness); ok {
		if here, err := source.LocalLogins(a, s.cfg.Home); err != nil || here[host] != "" {
			return errors.Join(err, fmt.Errorf("%s is still signed in to %s", harness, host))
		}
	}
	_, err := s.decide(ctx, harness, how{mine: func(name, hash string) bool { return name == host && hash == "" }})
	if err != nil {
		return errors.Join(err, s.leave(harness, func(name string) bool { return name == host }))
	}
	return nil
}

// leave notes logins that are gone from here, and that the store still has.
func (s *Syncer) leave(harness string, which func(name string) bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	free, err := s.take(ctx, harness)
	if err != nil {
		return err
	}
	defer free()
	return s.leaveNow(harness, which)
}

// leaveNow is leave for who has the turn of this harness.
func (s *Syncer) leaveNow(harness string, which func(name string) bool) error {
	r, ok := source.LoadRestored(s.cfg.StateDir, harness)
	if !ok {
		return nil
	}
	for name := range r.Logins {
		if which(name) && !slices.Contains(r.Leaving, name) {
			r.Leaving = append(r.Leaving, name)
		}
	}
	return source.SaveRestored(s.cfg.StateDir, r)
}

// Held is a CLI that signs in. It may write back at the end the logins that it
// read at the start, so nothing else touches its files until Release.
type Held struct {
	s       *Syncer
	harness string
	before  map[string]string
	Release func()
}

// Pause leaves the files of a CLI and what is stored of it apart until resume is
// called, except for what someone decides.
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

// Hold brings a CLI up to date before a sign-in, as far as ctx leaves time to.
func (s *Syncer) Hold(ctx context.Context, harness string) (*Held, error) {
	_, err := s.decide(ctx, harness, how{})
	h := &Held{s: s, harness: harness, Release: s.Pause(harness)}
	if a, ok := adapter.Get(harness); ok {
		h.before, _ = source.LocalLogins(a, s.cfg.Home)
	}
	return h, err
}

// SignedIn stores the login that the CLI just got: the one to host, when it
// knows several servers, or else what changed since Hold.
func (h *Held) SignedIn(ctx context.Context, host string) error {
	_, err := h.s.decide(ctx, h.harness, how{mine: func(name, hash string) bool {
		if host != "" {
			return name == host && hash != ""
		}
		return hash != "" && hash != h.before[name]
	}})
	if _, managed := source.LoadRestored(h.s.cfg.StateDir, h.harness); err != nil && !errors.Is(err, ErrNoLogin) && !managed {
		// Stored later, then: hauth got this login, nobody has to adopt it.
		r := source.Record{Manifest: bundle.Manifest{Harness: h.harness, Logins: map[string]string{}}}
		return errors.Join(err, source.SaveRestored(h.s.cfg.StateDir, r))
	}
	return err
}

// DeleteHarness removes the stored bundle and forgets the local record, after a
// sign-out of everything. It returns store.ErrNotFound when nothing was stored.
// If the store does not answer, this workspace stays signed out, and the logins
// it knows of are taken out of the store as soon as it does.
func (s *Syncer) DeleteHarness(ctx context.Context, harness string) error {
	free, err := s.take(ctx, harness)
	if err != nil {
		return err
	}
	defer free()
	r, managed := source.LoadRestored(s.cfg.StateDir, harness)
	gone := slices.Collect(maps.Values(r.Logins))
	b, _, err := s.cfg.Store.Get(ctx, s.cfg.User, harness)
	if a, ok := adapter.Get(harness); ok && err == nil {
		files, _ := bundle.Open(b)
		gone = slices.AppendSeq(gone, maps.Values(source.Logins(a, files)))
	}
	err = s.cfg.Store.Delete(ctx, s.cfg.User, harness, bundle.Manifest{
		Past:  remember(b.Manifest.Past, gone...),
		Ended: remember(b.Manifest.Ended, gone...),
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		if managed {
			err = errors.Join(err, s.leaveNow(harness, func(string) bool { return true }), source.MarkSignedOut(s.cfg.StateDir, harness))
		}
		return err
	}
	source.ClearRestored(s.cfg.StateDir, harness)
	return err
}
