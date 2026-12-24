package app

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/session"
)

const (
	// Someone who starts an agent also signs it in: only write once they left.
	waitingAlert = 2 * time.Minute
	failingAlert = 5 * time.Minute
	// An agent that fails seems to run during each new try, which can build an
	// image, and hauth sometimes answers Claude's question by itself.
	overAfter = 6 * time.Minute
	// A phone that could not be reached is tried again after this long, twice
	// as long each time up to maxRetryAlert.
	retryAlert    = 2 * time.Minute
	maxRetryAlert = 30 * time.Minute
	// Setups shorter than this end in front of whoever started them.
	longSetup = time.Minute
	// loginWarning is how long before a sign-in ends to say so.
	loginWarning = 5 * 24 * time.Hour
)

// sandboxes stands for the remote in the needs all sandboxes share.
const sandboxes = "sandboxes"

// need is something only the owner can settle.
type need struct {
	title, text string
	after       time.Duration
}

// watch turns the needs of agents into alerts, each sent once for as long as
// it lasts.
type watch struct {
	mu    sync.Mutex
	needs map[string]*lasting
}

type lasting struct {
	first, last time.Time
	next        time.Time // no alert leaves before
	wait        time.Duration
	told        bool // one arrived
}

// forget makes the needs of a remote new again, or those of all with an empty
// id. The owner who just acted wants to hear if that did not hold.
func (w *watch) forget(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	maps.DeleteFunc(w.needs, func(key string, _ *lasting) bool {
		return id == "" || strings.HasSuffix(key, " "+id)
	})
}

// settle records whether an alert arrived.
func (w *watch) settle(key string, arrived bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if l := w.needs[key]; l != nil {
		l.told = arrived
	}
}

// due returns what to tell the owner now, by key for settle.
func (w *watch) due(list []remote.Remote, now time.Time) map[string]need {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.needs == nil {
		w.needs = map[string]*lasting{}
	}
	out := map[string]need{}
	for key, n := range needsOf(list, now) {
		l := w.needs[key]
		if l == nil {
			l = &lasting{first: now}
			w.needs[key] = l
		}
		l.last = now
		if !l.told && now.Sub(l.first) >= n.after && !now.Before(l.next) {
			l.wait = min(max(2*l.wait, retryAlert), maxRetryAlert)
			l.next = now.Add(l.wait)
			out[key] = n
		}
	}
	maps.DeleteFunc(w.needs, func(_ string, l *lasting) bool { return now.Sub(l.last) > overAfter })
	return out
}

// withLogins marks the agents of this host that fail because their CLI is
// signed out. Those in a sandbox already know.
func (a *App) withLogins(ctx context.Context, list []remote.Remote) []remote.Remote {
	list = slices.Clone(list)
	for i, r := range list {
		if r.Sandboxed() || r.Harness == "opencode" || r.State != remote.StateRetrying && r.State != remote.StateFailed {
			continue
		}
		if ad, ok := adapter.Get(r.Harness); ok {
			st := a.probe(ctx, ad, true)
			list[i].NeedsLogin = st.Source == adapter.SourceNone || st.Valid == adapter.ValidityInvalid
		}
	}
	return list
}

var brands = map[string]string{"claude": "Claude", "codex": "Codex"}

func needsOf(list []remote.Remote, now time.Time) map[string]need {
	out := map[string]need{}
	waiting := map[string][]string{} // names, by the sign-in they share
	brand := map[string]string{}
	for _, r := range list {
		switch {
		case r.State == remote.StateStopped:
		case r.Starting: // or hauth is answering Claude's question
		case r.NeedsLogin && (r.SharesLogin() || !r.Sandboxed()):
			login, name := sandboxes, r.Name
			if !r.Sandboxed() {
				login = r.Harness
			}
			if r.Harness == "codex" { // one for all projects, named after it
				name = brands[r.Harness]
			}
			waiting[login] = append(waiting[login], name)
			brand[login] = brands[r.Harness]
		case r.NeedsLogin:
			out["login "+r.ID] = need{r.Name + " needs you", "Sign in on hauth's page.", waitingAlert}
		case r.AsksConsent:
			out["consent "+r.ID] = need{r.Name + " needs you", "Allow Claude's Remote Control on hauth's page.", waitingAlert}
		case r.State == remote.StateRetrying || r.State == remote.StateFailed:
			out["failing "+r.ID] = need{r.Name + " keeps failing", "hauth's page says why.", failingAlert}
		case !r.LoginEndsAt.IsZero() && r.LoginEndsAt.Sub(now) < loginWarning && r.SharesLogin():
			day := r.LoginEndsAt.Local().Format("Jan 2")
			out["ends "+day] = need{"Sign in to Claude before " + day, "Your agents stop when the current sign-in ends.", 0}
		}
	}
	for login, names := range waiting {
		title, text := names[0]+" needs you", "Sign in to "+brand[login]+" on hauth's page"
		if len(names) > 1 {
			title = fmt.Sprintf("%d agents need you", len(names))
			text += ": " + strings.Join(names, ", ")
		}
		out["login "+login] = need{title, text + ".", waitingAlert}
	}
	return out
}

// tell sends an alert without holding up what caused it, then says whether it
// arrived.
func (a *App) tell(n need, done func(arrived bool)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := a.alerts.Send(ctx, n.title, n.text)
		if err != nil {
			a.cfg.Logf("alert: %v", err)
		}
		if done != nil {
			done(err == nil)
		}
	}()
}

// tellSetup says how a long setup ended.
func (a *App) tellSetup(name string, started time.Time, state session.State) {
	if time.Since(started) < longSetup {
		return
	}
	switch state {
	case session.StateSucceeded:
		a.tell(need{title: name + " is set up", text: "Open it from hauth's page."}, nil)
	case session.StateFailed:
		a.tell(need{title: name + " could not be set up", text: "hauth's page says why, and can try again."}, nil)
	}
}

// Alerts implements kiosk.Controller.
func (a *App) Alerts() kiosk.AlertsView { return kiosk.AlertsView{Address: a.alerts.Address()} }

// SetAlerts implements kiosk.Controller.
func (a *App) SetAlerts(ctx context.Context, address string) error {
	if err := a.alerts.Set(ctx, address); err != nil {
		return err
	}
	a.remotesChanged()
	return nil
}
