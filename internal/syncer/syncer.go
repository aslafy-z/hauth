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
	"slices"
	"strings"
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

// ErrStillHere says that a CLI kept a login after its sign-out.
var ErrStillHere = errors.New("still signed in")

// SignedOut takes a login out of the store after the sign-out of one server. If
// the store does not answer, that is done as soon as it does.
func (s *Syncer) SignedOut(ctx context.Context, harness, host string) error {
	return s.signedOut(ctx, harness, how{}, host)
}

// SignedOutOfAll takes some logins out of the store after a sign-out of all that
// is here. The stored ones that are not among them stay there, and do not come
// here.
func (s *Syncer) SignedOutOfAll(ctx context.Context, harness string, hosts ...string) error {
	if err := source.MarkSignedOut(s.cfg.StateDir, harness); err != nil {
		return err
	}
	if _, managed := source.LoadRestored(s.cfg.StateDir, harness); !managed {
		return nil
	}
	return s.signedOut(ctx, harness, how{out: true}, hosts...)
}

func (s *Syncer) signedOut(ctx context.Context, harness string, h how, hosts ...string) error {
	if a, ok := adapter.Get(harness); ok {
		here, err := source.LocalLogins(a, s.cfg.Home)
		if err != nil {
			return err
		}
		for _, host := range hosts {
			if here[host] != "" {
				return fmt.Errorf("%w: %s", ErrStillHere, strings.TrimSpace(harness+" "+host))
			}
		}
	}
	if err := s.Leave(ctx, harness, hosts...); err != nil {
		return err
	}
	h.mine = func(name, hash string) bool { return hash == "" && slices.Contains(hosts, name) }
	_, err := s.decide(ctx, harness, h)
	return err
}

// Leave notes that hauth is about to sign out of some logins here: whatever
// happens before SignedOut, the store hears of it.
func (s *Syncer) Leave(ctx context.Context, harness string, hosts ...string) error {
	free, err := s.take(ctx, harness)
	if err != nil {
		return err
	}
	defer free()
	r, managed := source.LoadRestored(s.cfg.StateDir, harness)
	leaving := slices.Clone(r.Leaving)
	for _, host := range hosts {
		if !slices.Contains(leaving, host) {
			leaving = append(leaving, host)
		}
	}
	if !managed || len(leaving) == len(r.Leaving) {
		return nil
	}
	r.Leaving = leaving
	return source.SaveRestored(s.cfg.StateDir, r)
}

// Held is a CLI that signs in. It may write back at the end the logins that it
// read at the start, so nothing else touches its files until Release.
type Held struct {
	s       *Syncer
	harness string
	before  map[string]string // the logins here
	known   map[string]string // those of the record, some of them signed out of by hand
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
		r, _ := source.LoadRestored(s.cfg.StateDir, harness)
		h.known = r.Logins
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
	}, came: func(name string) bool { return h.before[name] == "" && h.known[name] == "" }})
	if _, managed := source.LoadRestored(h.s.cfg.StateDir, h.harness); err != nil && !errors.Is(err, ErrNoLogin) && !managed {
		// Stored later, then: hauth got this login, nobody has to adopt it.
		r := source.Record{Manifest: bundle.Manifest{Harness: h.harness, Logins: map[string]string{}}}
		return errors.Join(err, source.SaveRestored(h.s.cfg.StateDir, r))
	}
	return err
}

// DeleteHarness removes what is stored of a CLI. The logins that are here stay
// until the next sign-in, as in the other workspaces. It returns
// store.ErrNotFound when nothing was stored.
func (s *Syncer) DeleteHarness(ctx context.Context, harness string) error {
	free, err := s.take(ctx, harness)
	if err != nil {
		return err
	}
	defer free()
	r, managed := source.LoadRestored(s.cfg.StateDir, harness)
	a, _ := adapter.Get(harness)
	for range 5 {
		b, rev, gerr := s.cfg.Store.Get(ctx, s.cfg.User, harness)
		stored := map[string]string{}
		if gerr != nil {
			rev = store.AnyRev // one that cannot be read goes too
		} else if a != nil {
			files, _ := bundle.Open(b)
			stored = source.Logins(a, files)
		}
		past := join(b.Manifest.Past, r.Past, each(r.Logins), each(stored))
		last := bundle.Manifest{Past: past, Ended: past}
		if err = s.cfg.Store.Delete(ctx, s.cfg.User, harness, rev, last); errors.Is(err, store.ErrCASConflict) {
			continue
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var here map[string]string
		if a != nil {
			here, _ = source.LocalLogins(a, s.cfg.Home)
		}
		if !managed || len(here) == 0 {
			source.ClearRestored(s.cfg.StateDir, harness)
			return err
		}
		r.Past, r.Ended = past, past
		return errors.Join(err, source.SaveRestored(s.cfg.StateDir, r))
	}
	return err
}
