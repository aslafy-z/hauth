// Package app wires adapters, sessions, the syncer, and the kiosk together.
// It implements kiosk.Controller and owns the one-active-session-per-harness
// rule and the post-login store push.
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/alert"
	"github.com/aslafy-z/hauth/internal/installer"
	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/session"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/syncer"
	"github.com/aslafy-z/hauth/internal/version"
)

// Config wires an App.
type Config struct {
	User     string
	Instance string
	Home     string
	StateDir string
	// Syncer is nil when no store is configured; logins then stay local.
	Syncer *syncer.Syncer
	// Shared is set when other machines may use the store too.
	Shared bool
	// Remotes supervises remote control servers; nil turns the feature off.
	Remotes *remote.Manager
	Logf    func(format string, args ...any)
	// Latest looks up the latest release of hauth; nil when nobody asks.
	Latest func(context.Context) (string, error)
	// Ready, if set, is called once the page listens.
	Ready func()
}

// App implements kiosk.Controller.
type App struct {
	cfg Config

	beginning sync.Mutex // held while a session takes a slot
	mu        sync.Mutex
	sessions  map[string]*session.Session // by session id
	byHarness map[string]string           // harness -> active session id
	given     map[string]bool             // what pages got of the agents since the last check
	artifacts map[string]*sessionArtifacts
	status    map[string]cachedStatus
	answered  map[string]time.Time // remote -> when Claude's question was last answered
	answering bool
	preparing map[string]int                // agent that may start others -> how many are being prepared for it
	failed    map[string]failedChild        // same agent -> the last one that could not be prepared
	doors     map[string]context.CancelFunc // agent that may start others -> closes its socket
	latest    string                        // release of hauth, "" until it is known

	follows sync.WaitGroup // what goes on once a session has ended
	authors chan struct{}  // says that an account changed

	projects projectList
	alerts   *alert.Sender
	needs    watch

	subMu sync.Mutex
	subs  map[int]chan kiosk.Event
	nextS int
}

// sessionArtifacts accumulates what a login session has surfaced so far.
// Live events are not replayed to clients that connect mid-login; these
// fields ride along in HarnessView instead.
type sessionArtifacts struct {
	url, code, prompt string
}

type cachedStatus struct {
	st        adapter.Status
	of        string // the logins it is about, as whatIsHere gives them
	at        time.Time
	expensive bool
}

const (
	cheapStatusTTL     = 15 * time.Second
	expensiveStatusTTL = 5 * time.Minute
)

// New builds an App.
func New(cfg Config) *App {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &App{
		cfg:       cfg,
		sessions:  map[string]*session.Session{},
		byHarness: map[string]string{},
		given:     map[string]bool{},
		artifacts: map[string]*sessionArtifacts{},
		status:    map[string]cachedStatus{},
		subs:      map[int]chan kiosk.Event{},
		alerts:    alert.New(cfg.Home),
		authors:   make(chan struct{}, 1),
	}
}

func (a *App) publish(ev kiosk.Event) {
	a.subMu.Lock()
	defer a.subMu.Unlock()
	for _, ch := range a.subs {
		select {
		case ch <- ev:
		default: // slow subscriber: drop rather than block the app
		}
	}
}

// Subscribe implements kiosk.Controller.
func (a *App) Subscribe() (<-chan kiosk.Event, func()) {
	a.subMu.Lock()
	defer a.subMu.Unlock()
	id := a.nextS
	a.nextS++
	ch := make(chan kiosk.Event, 64)
	a.subs[id] = ch
	return ch, func() {
		a.subMu.Lock()
		defer a.subMu.Unlock()
		if c, ok := a.subs[id]; ok {
			delete(a.subs, id)
			close(c)
		}
	}
}

func (a *App) probe(ctx context.Context, ad adapter.Adapter, cheap bool) adapter.Status {
	name := ad.Name()
	a.mu.Lock()
	c, ok := a.status[name]
	a.mu.Unlock()
	ttl := cheapStatusTTL
	if ok && c.expensive {
		ttl = expensiveStatusTTL
	}
	of := a.whatIsHere(ad)
	if ok && cheap && c.of == of && time.Since(c.at) < ttl {
		return c.st
	}
	st, err := ad.Probe(ctx, cheap)
	if err != nil {
		a.cfg.Logf("probe %s: %v", name, err)
		src, detail := source.Resolve(ad, a.cfg.Home, a.cfg.StateDir)
		st = adapter.Status{Source: src, Detail: detail, Valid: adapter.ValidityUnknown, CheckedAt: time.Now()}
	}
	if st.CheckedAt.IsZero() {
		st.CheckedAt = time.Now()
	}
	a.mu.Lock()
	a.status[name] = cachedStatus{st: st, of: of, at: time.Now(), expensive: !cheap}
	a.mu.Unlock()
	return st
}

// whatIsHere changes with the logins of a CLI, or with where they come from. A
// terminal or another workspace can change them at any time.
func (a *App) whatIsHere(ad adapter.Adapter) string {
	src, detail := source.Resolve(ad, a.cfg.Home, a.cfg.StateDir)
	logins, err := source.LocalLogins(ad, a.cfg.Home)
	return fmt.Sprint(src, detail, logins, err)
}

func (a *App) invalidate(harness string) {
	a.mu.Lock()
	delete(a.status, harness)
	a.mu.Unlock()
}

func (a *App) view(ctx context.Context, ad adapter.Adapter, st adapter.Status) kiosk.HarnessView {
	name := ad.Name()
	v := kiosk.HarnessView{
		Name:      name,
		Source:    st.Source.String(),
		Detail:    st.Detail,
		Validity:  st.Valid.String(),
		Account:   st.Account,
		CheckedAt: st.CheckedAt,

		LoginEndsAt: st.LoginEndsAt,
		Shared:      a.cfg.Shared,

		Refresh: ad.Refresh().String(),
	}
	for _, m := range ad.Methods() {
		v.Methods = append(v.Methods, kiosk.MethodView{ID: m.ID, Title: m.Title, Input: m.Input.String()})
	}
	if h, ok := ad.(adapter.Hosted); ok {
		v.DefaultHost = h.DefaultHost()
		for _, s := range st.Hosts {
			hv := kiosk.HostView{Host: s.Host, Account: s.Account, Validity: s.Valid.String()}
			if a.cfg.Remotes != nil {
				hv.Author = a.cfg.Remotes.Author(ctx, s.Host)
			}
			v.Hosts = append(v.Hosts, hv)
		}
	}
	// A cheap probe that cannot decide validity means a real check costs a
	// network call (or worse); surface an explicit button instead.
	v.CheckIsExpensive = st.Valid == adapter.ValidityUnknown

	if installer.Known(name) {
		v.Installed = installer.Installed(name)
		v.CanInstall = !v.Installed
	} else {
		// Unmapped harnesses (e.g. the fake adapter) must not be blocked
		// on installation state.
		v.Installed = true
	}

	switch st.Source {
	case adapter.SourceEnv:
		v.CanLogout = false
		v.LogoutReason = fmt.Sprintf("set by the environment (%s); remove it from your workspace config", strings.TrimPrefix(st.Detail, "env "))
		v.CanLogin = !ad.EnvOverridesFiles()
		if !v.CanLogin {
			v.LoginReason = "the environment variable wins over files for this CLI"
		}
	case adapter.SourceNone:
		v.CanLogin = true
	case adapter.SourceStore, adapter.SourceFileExternal:
		v.CanLogin = true
		v.CanLogout = true
	}
	if st.Source == adapter.SourceFileExternal && a.cfg.Syncer != nil {
		v.CanAdopt = true
	}
	if !v.Installed {
		v.CanLogin = false
		v.LoginReason = "CLI not installed"
	}

	a.mu.Lock()
	if id, ok := a.byHarness[name]; ok {
		// The setup of an agent that has the name of its CLI is not a sign-in.
		if s := a.sessions[id]; s != nil && s.Method().ID != "create" {
			state, _ := s.State()
			v.SessionID = id
			v.SessionMethod, v.SessionInput, v.SessionSite = s.Method().ID, s.Method().Input.String(), s.Method().Site
			v.SessionState = string(state)
			if art := a.artifacts[name]; art != nil {
				v.SessionURL = art.url
				v.SessionCode = art.code
				v.SessionPrompt = art.prompt
			}
			if state == session.StateFailed {
				v.SessionError = whyFailed(s, v.SessionURL)
			}
		}
	}
	a.mu.Unlock()
	return v
}

// Statuses implements kiosk.Controller with cheap probes only.
func (a *App) Statuses(ctx context.Context) []kiosk.HarnessView {
	var out []kiosk.HarnessView
	for _, ad := range adapter.All() {
		out = append(out, a.view(ctx, ad, a.probe(ctx, ad, true)))
	}
	return out
}

// Check implements kiosk.Controller: an explicit, possibly expensive probe.
// A fresh expensive result is served from cache unless force is set, so
// every page load can safely re-check without burning probes that cost a
// network or model call.
func (a *App) Check(ctx context.Context, harness string, force bool) (kiosk.HarnessView, error) {
	ad, ok := adapter.Get(harness)
	if !ok {
		return kiosk.HarnessView{}, fmt.Errorf("no CLI is named %q", harness)
	}
	if !force {
		a.mu.Lock()
		c, ok := a.status[harness]
		a.mu.Unlock()
		if ok && c.expensive && c.of == a.whatIsHere(ad) && time.Since(c.at) < expensiveStatusTTL {
			return a.view(ctx, ad, c.st), nil
		}
	}
	st := a.probe(ctx, ad, false)
	return a.view(ctx, ad, st), nil
}

func newSessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// hold prepares a sign-in to host: the CLI may write back at the end the logins
// to all servers as it reads them now. They are brought up to date, here and in
// the store, then left alone until the end. It returns nil without a store.
func (a *App) hold(ctx context.Context, ad adapter.Adapter, host string) *syncer.Held {
	sy := a.cfg.Syncer
	if sy == nil {
		adapter.RenewOthers(ctx, ad, host)
		return nil
	}
	// A store that does not answer is no reason not to sign in.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := sy.Follow(ctx, ad); err != nil {
		a.cfg.Logf("sync %s before a sign-in: %v", ad.Name(), err)
	}
	adapter.RenewOthers(ctx, ad, host)
	held, err := sy.Hold(ctx, ad.Name())
	if err != nil {
		a.cfg.Logf("sync %s before a sign-in: %v", ad.Name(), err)
	}
	return held
}

// StartLogin implements kiosk.Controller. Starting a new session for a
// harness cancels the previous one.
func (a *App) StartLogin(ctx context.Context, harness, host, method string) (string, error) {
	ad, ok := adapter.Get(harness)
	if !ok {
		return "", fmt.Errorf("no CLI is named %q", harness)
	}
	m, err := adapter.FindMethod(ad, host, method)
	if err != nil {
		return "", err
	}
	var held *syncer.Held
	if !m.Aside {
		held = a.hold(ctx, ad, m.Site)
	}
	release := func() {
		if held != nil {
			held.Release()
		}
	}

	// As soon as the detector sees success, and again at process exit, since
	// the CLI may write its files until then.
	signedIn := func() {
		if held == nil {
			return
		}
		if err := held.SignedIn(context.Background(), m.Site); err != nil {
			a.cfg.Logf("push after login %s: %v", harness, err)
		}
		a.invalidate(harness)
		a.publish(kiosk.Event{Type: "status_changed", Harness: harness})
	}
	id, s, err := a.begin(ctx, harness, m, func() {
		// Give the CLI a moment to finish writing credential files.
		time.AfterFunc(2*time.Second, signedIn)
	})
	if err != nil {
		release()
		return "", err
	}

	a.follows.Go(func() {
		<-s.Done()
		state, code := s.State()
		a.cfg.Logf("session %s (%s/%s) finished: %s (exit %d)", id, harness, m.ID, state, code)
		if state == session.StateSucceeded && !m.Aside {
			// hauth ran this login itself, so recording and pushing the
			// result is not silent adoption.
			signedIn()
			a.accountsChanged()
			a.needs.forget(harness)
			a.wakeRemotes(func(r remote.Remote) bool { return r.Harness == harness && r.Place == remote.PlaceHost })
		}
		release()
		a.invalidate(harness)
		a.publish(kiosk.Event{Type: "session_state", Harness: harness, SessionID: id, State: string(state)})
		a.publish(kiosk.Event{Type: "status_changed", Harness: harness})
	})
	return id, nil
}

// begin runs a command in a slot (a harness name or a remote id), in place of
// what runs there, unless that has to end by itself.
func (a *App) begin(ctx context.Context, slot string, m adapter.Method, success func()) (string, *session.Session, error) {
	// Of two at once, neither would see the other: one would run on, out of
	// reach.
	a.beginning.Lock()
	defer a.beginning.Unlock()

	a.mu.Lock()
	oldID := a.byHarness[slot]
	if old := a.sessions[oldID]; old != nil {
		if state, _ := old.State(); state == session.StateRunning {
			if why := map[string]string{"create": "this agent is still being prepared", "update": "an update is running: try again in a minute"}[old.Method().ID]; why != "" {
				a.mu.Unlock()
				return "", nil, errors.New(why)
			}
		}
		old.Cancel()
	}
	delete(a.sessions, oldID)
	delete(a.byHarness, slot)
	a.artifacts[slot] = &sessionArtifacts{}
	a.mu.Unlock()

	id := newSessionID()
	// The request ends before the session.
	s, err := session.Start(context.WithoutCancel(ctx), slot, m, session.Options{
		Home:     a.cfg.Home,
		StateDir: a.cfg.StateDir,
		OnEvent:  a.sessionEvents(slot, id, success),
	})
	if err != nil {
		return "", nil, err
	}
	a.mu.Lock()
	a.sessions[id] = s
	a.byHarness[slot] = id
	a.mu.Unlock()
	a.publish(kiosk.Event{Type: "session_state", Harness: slot, SessionID: id, State: string(session.StateRunning)})
	return id, s, nil
}

// sessionEvents records what a session surfaces under its slot (a harness
// name or a remote id) and forwards it to open pages. Failure surfaces via
// session_state instead.
func (a *App) sessionEvents(slot, id string, success func()) func(adapter.Event) {
	return func(ev adapter.Event) {
		out := kiosk.Event{Harness: slot, SessionID: id, URL: ev.URL, Code: ev.Code, Prompt: ev.Prompt}
		a.mu.Lock()
		art := a.artifacts[slot]
		if art == nil {
			art = &sessionArtifacts{}
			a.artifacts[slot] = art
		}
		switch ev.Kind {
		case adapter.EventURL:
			art.url = ev.URL
			out.Type = "session_url"
		case adapter.EventCode:
			art.code = ev.Code
			out.Type = "session_code"
		case adapter.EventPrompt:
			art.prompt = ev.Prompt
			out.Type = "session_prompt"
		case adapter.EventRefused:
			out.Type = "session_refused"
		}
		a.mu.Unlock()
		if out.Type != "" {
			a.publish(out)
		} else if ev.Kind == adapter.EventSuccess && success != nil {
			success()
		}
	}
}

// SendInput implements kiosk.Controller.
func (a *App) SendInput(ctx context.Context, sessionID, text string) error {
	_ = ctx
	a.mu.Lock()
	s := a.sessions[sessionID]
	a.mu.Unlock()
	if s == nil {
		return errors.New("unknown session")
	}
	return s.SendLine(text)
}

// CancelSession implements kiosk.Controller.
func (a *App) CancelSession(ctx context.Context, sessionID string) error {
	_ = ctx
	a.mu.Lock()
	s := a.sessions[sessionID]
	a.mu.Unlock()
	if s == nil {
		return errors.New("unknown session")
	}
	s.Cancel()
	return nil
}

// Logout implements kiosk.Controller. Order: CLI-native logout first (the
// adapter does that), then store cleanup when the credentials were ours.
// The agents that worked with this login stop.
func (a *App) Logout(ctx context.Context, harness string) error {
	var held error
	err := a.logout(ctx, harness, func() {
		if a.cfg.Remotes == nil {
			return
		}
		ctx, cancel := detached(ctx)
		defer cancel()
		held = a.cfg.Remotes.DropLogin(ctx, func(r remote.Remote) bool { return r.Harness == harness && r.Place == remote.PlaceHost })
		a.remotesChanged()
	})
	return errors.Join(err, held)
}

// logout calls ended once the login is gone from here, whatever else fails.
func (a *App) logout(ctx context.Context, harness string, ended func()) error {
	ad, ok := adapter.Get(harness)
	if !ok {
		return fmt.Errorf("no CLI is named %q", harness)
	}
	src, _ := source.Resolve(ad, a.cfg.Home, a.cfg.StateDir)
	if src == adapter.SourceEnv {
		return fmt.Errorf("%s is managed by the environment; hauth cannot unset it", harness)
	}
	here, _ := source.LocalLogins(ad, a.cfg.Home)
	ours, done := a.signsOut(ctx, ad, slices.Collect(maps.Keys(here)))
	defer done()
	if err := ad.Logout(ctx, src); err != nil {
		return err
	}
	defer func() {
		ended()
		a.accountsChanged()
		a.invalidate(harness)
		a.publish(kiosk.Event{Type: "status_changed", Harness: harness})
	}()
	if a.cfg.Syncer == nil {
		source.ClearRestored(a.cfg.StateDir, harness)
		return nil
	}
	return stillStored(a.cfg.Syncer.SignedOutOfAll(ctx, harness, ours...))
}

// signsOut tells the syncer of a sign-out to come, and keeps it from the files
// until done. It returns those of the logins that are hauth's: what is stored
// in place of another one is not what the sign-out is about.
func (a *App) signsOut(ctx context.Context, ad adapter.Adapter, hosts []string) (ours []string, done func()) {
	sy := a.cfg.Syncer
	if sy == nil {
		return nil, func() {}
	}
	// A store that does not answer is no reason not to sign out.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	held, err := sy.Hold(ctx, ad.Name()) // a login renewed just now is hauth's too
	if err != nil {
		a.cfg.Logf("sync %s before a sign-out: %v", ad.Name(), err)
	}
	for _, host := range hosts {
		if source.Ours(ad, a.cfg.Home, a.cfg.StateDir, host) {
			ours = append(ours, host)
		}
	}
	if err := sy.Leave(ctx, ad.Name(), ours...); err != nil {
		a.cfg.Logf("sign out of %s: %v", ad.Name(), err)
	}
	return ours, held.Release
}

func stillStored(err error) error {
	if err == nil || errors.Is(err, syncer.ErrStillHere) {
		return err
	}
	return fmt.Errorf("signed out here; the store does not answer and still has it for now: %w", err)
}

// followAuthors has git make commits as the accounts signed in to, whoever
// changes them: the page, a terminal, or the store.
func (a *App) followAuthors(ctx context.Context) {
	said := ""
	for {
		changed, err := a.cfg.Remotes.SetAuthors(ctx)
		if err != nil && err.Error() != said {
			said = err.Error()
			a.cfg.Logf("who makes commits: %v", err)
		}
		if changed {
			for _, ad := range adapter.All() {
				if _, ok := ad.(adapter.Hosted); ok {
					a.publish(kiosk.Event{Type: "status_changed", Harness: ad.Name()})
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-a.authors:
		case <-time.After(pollEvery):
		}
	}
}

// accountsChanged spares followAuthors the wait.
func (a *App) accountsChanged() {
	select {
	case a.authors <- struct{}{}:
	default:
	}
}

// LogoutHost implements kiosk.Controller. The store follows: it gets the file
// that is left.
func (a *App) LogoutHost(ctx context.Context, harness, host string) error {
	ad, _ := adapter.Get(harness)
	h, ok := ad.(adapter.Hosted)
	if !ok || !slices.Contains(h.Hosts(), host) {
		return fmt.Errorf("%s is not signed in to %s", harness, host)
	}
	if len(h.Hosts()) == 1 {
		return a.Logout(ctx, harness)
	}
	src, _ := source.Resolve(ad, a.cfg.Home, a.cfg.StateDir)
	if src == adapter.SourceEnv {
		return fmt.Errorf("%s is managed by the environment; hauth cannot unset it", harness)
	}
	ours, done := a.signsOut(ctx, ad, []string{host})
	defer done()
	if err := h.LogoutHost(ctx, host); err != nil {
		return err
	}
	defer func() {
		a.accountsChanged()
		a.invalidate(harness)
		a.publish(kiosk.Event{Type: "status_changed", Harness: harness})
	}()
	if len(ours) > 0 {
		return stillStored(a.cfg.Syncer.SignedOut(ctx, harness, host))
	}
	return nil
}

// Relogin implements kiosk.Controller: logout, then the default method, as
// one operation so the user never ends up half logged out. The logins to other
// servers than the default one stay, and agents at work go on.
func (a *App) Relogin(ctx context.Context, harness string) (string, error) {
	out := func() error { return a.logout(ctx, harness, func() {}) }
	if ad, _ := adapter.Get(harness); ad != nil {
		if h, ok := ad.(adapter.Hosted); ok && len(h.Hosts()) > 0 {
			out = func() error {
				if !slices.Contains(h.Hosts(), h.DefaultHost()) {
					return nil
				}
				return a.LogoutHost(ctx, harness, h.DefaultHost())
			}
		}
	}
	if err := out(); err != nil {
		return "", err
	}
	return a.StartLogin(ctx, harness, "", "")
}

// Install implements kiosk.Controller: run the harness CLI installation in
// a session so the UI streams progress like a login flow. It reuses the
// one-session-per-harness slot.
func (a *App) Install(ctx context.Context, harness string) (string, error) {
	if _, ok := adapter.Get(harness); !ok {
		return "", fmt.Errorf("no CLI is named %q", harness)
	}
	if !installer.Known(harness) {
		return "", fmt.Errorf("hauth cannot install %q", harness)
	}
	// Run our own `install` subcommand in the pty so the installer's
	// progress streams through the session like a login flow.
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate hauth binary: %w", err)
	}
	argv := []string{self, "install", harness}
	m := adapter.Method{
		ID:      "install",
		Title:   "Install",
		Argv:    argv,
		Input:   adapter.InputNone,
		Timeout: 10 * time.Minute,
	}

	return a.startTool(ctx, harness, m, nil)
}

// startTool runs a helper command in a slot.
func (a *App) startTool(ctx context.Context, slot string, m adapter.Method, done func(session.State)) (string, error) {
	id, s, err := a.begin(ctx, slot, m, nil)
	if err != nil {
		return "", err
	}

	a.follows.Go(func() {
		<-s.Done()
		state, code := s.State()
		a.cfg.Logf("%s session %s (%s) finished: %s (exit %d)", m.ID, id, slot, state, code)
		a.invalidate(slot)
		a.publish(kiosk.Event{Type: "session_state", Harness: slot, SessionID: id, State: string(state)})
		a.publish(kiosk.Event{Type: "status_changed", Harness: slot})
		if done != nil {
			done(state)
		}
	})
	return id, nil
}

// Adopt implements kiosk.Controller: explicit adoption of file-external
// credentials into the store. Never automatic.
func (a *App) Adopt(ctx context.Context, harness string) error {
	if a.cfg.Syncer == nil {
		return errors.New("no store configured")
	}
	if _, ok := adapter.Get(harness); !ok {
		return fmt.Errorf("no CLI is named %q", harness)
	}
	if err := a.cfg.Syncer.Adopt(ctx, harness); err != nil {
		return err
	}
	a.invalidate(harness)
	a.publish(kiosk.Event{Type: "status_changed", Harness: harness})
	return nil
}

type attached struct{ s *session.Session }

func (w attached) Subscribe() (<-chan []byte, func()) { return w.s.Subscribe() }
func (w attached) Write(p []byte) (int, error) {
	if err := w.s.Write(string(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}
func (w attached) SendLine(text string) error     { return w.s.SendLine(text) }
func (w attached) Resize(rows, cols uint16) error { return w.s.Resize(rows, cols) }
func (w attached) Done() <-chan struct{}          { return w.s.Done() }

// Attach implements kiosk.Controller.
func (a *App) Attach(sessionID string) (kiosk.AttachedSession, bool) {
	a.mu.Lock()
	s := a.sessions[sessionID]
	a.mu.Unlock()
	if s == nil {
		return nil, false
	}
	return attached{s: s}, true
}

// RunAgent restores from the store, starts the sync loop, and serves the
// kiosk until ctx is canceled. With noUI, only the sync loop runs. A light
// poller publishes status_changed when the logins of a CLI change without the
// page.
func (a *App) RunAgent(ctx context.Context, opts kiosk.Options, noUI bool) error {
	if a.cfg.Remotes != nil {
		following, stop := context.WithCancel(ctx)
		defer stop()
		a.follows.Go(func() { a.followAuthors(following) })
	}
	errCh := make(chan error, 2)
	if a.cfg.Syncer != nil {
		sctx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			errCh <- a.cfg.Syncer.Run(sctx)
		}()
		// Its end stores the last change.
		defer func() {
			stop()
			select {
			case <-done:
			case <-time.After(8 * time.Second):
			}
		}()
	} else if noUI && (a.cfg.Remotes == nil || !errors.Is(a.cfg.Remotes.Systemd(ctx), remote.ErrNoSystemd)) {
		return errors.New("nothing to do: no store, no page, and no agents to keep up")
	}
	if !noUI {
		srv, err := kiosk.New(a, opts)
		if err != nil {
			return err
		}
		if err := srv.Listen(); err != nil {
			return err
		}
		a.cfg.Logf("the page listens on http://%s", srv.Addr())
		go func() { errCh <- srv.Serve(ctx) }()
		wctx, stop := context.WithCancel(ctx)
		var watches sync.WaitGroup
		watches.Go(func() { a.pollStatus(wctx) })
		watches.Go(func() { a.pollRemotes(wctx) })
		if a.cfg.Latest != nil {
			watches.Go(func() { a.watchReleases(wctx) })
		}
		defer func() {
			stop()
			done := make(chan struct{})
			go func() { watches.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}()
	}
	if a.cfg.Ready != nil {
		a.cfg.Ready()
	}
	defer a.endSetups()
	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

// endSetups stops the setups that run, and gives them the time to start again
// the agent they were changing.
func (a *App) endSetups() {
	var running []*session.Session
	a.mu.Lock()
	for _, s := range a.sessions {
		if state, _ := s.State(); state == session.StateRunning && s.Method().ID == "create" {
			running = append(running, s)
		}
	}
	a.mu.Unlock()
	late := time.After(10 * time.Second)
	for _, s := range running {
		s.Cancel()
	}
	for _, s := range running {
		select {
		case <-s.Done():
		case <-late:
			return
		}
	}
}

// watchReleases asks once a day whether a newer hauth is out.
func (a *App) watchReleases(ctx context.Context) {
	told := false
	for {
		wait := 24 * time.Hour
		latest, err := a.cfg.Latest(ctx)
		if err != nil {
			wait = time.Hour
			if !told && ctx.Err() == nil {
				told = true
				a.cfg.Logf("cannot tell whether a newer hauth is out: %v", err)
			}
		} else {
			a.mu.Lock()
			known := a.latest == latest
			a.latest = latest
			a.mu.Unlock()
			if !known && version.Newer(latest, version.Version) {
				a.cfg.Logf("hauth %s is out, this is %s", latest, version.Version)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// newerRelease is the latest release when it is newer than this hauth.
func (a *App) newerRelease() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if version.Newer(a.latest, version.Version) {
		return a.latest
	}
	return ""
}

func (a *App) pollStatus(ctx context.Context) {
	last := map[string]string{}
	for _, ad := range adapter.All() {
		last[ad.Name()] = a.whatIsHere(ad)
	}
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			for _, ad := range adapter.All() {
				if now := a.whatIsHere(ad); now != last[ad.Name()] {
					last[ad.Name()] = now
					a.publish(kiosk.Event{Type: "status_changed", Harness: ad.Name()})
				}
			}
		}
	}
}
