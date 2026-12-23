package app

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/session"
)

const (
	// Someone who starts an agent also signs it in: only write once they left.
	waitingAlert = 2 * time.Minute
	failingAlert = 5 * time.Minute
	// An agent that fails seems to run for a moment at each new try.
	overAfter = time.Minute
	// Setups shorter than this end in front of whoever started them.
	longSetup = time.Minute
	// loginWarning is how long before a sign-in ends to say so.
	loginWarning = 5 * 24 * time.Hour
)

// need is something only the owner can settle.
type need struct {
	title, text string
	after       time.Duration
}

// watch turns the needs of agents into alerts, each sent once for as long as
// it lasts.
type watch struct {
	needs map[string]*lasting
}

type lasting struct {
	first, last time.Time
	told        bool
}

// due returns what to tell the owner now.
func (w *watch) due(list []remote.Remote, now time.Time) []need {
	if w.needs == nil {
		w.needs = map[string]*lasting{}
	}
	var out []need
	current := needsOf(list, now)
	for _, key := range slices.Sorted(maps.Keys(current)) {
		l := w.needs[key]
		if l == nil {
			l = &lasting{first: now}
			w.needs[key] = l
		}
		l.last = now
		if n := current[key]; !l.told && now.Sub(l.first) >= n.after {
			l.told = true
			out = append(out, n)
		}
	}
	maps.DeleteFunc(w.needs, func(_ string, l *lasting) bool { return now.Sub(l.last) > overAfter })
	return out
}

func needsOf(list []remote.Remote, now time.Time) map[string]need {
	out := map[string]need{}
	var waiting []string // for the one sign-in that sandboxes share
	for _, r := range list {
		switch {
		case r.State == remote.StateStopped:
		case r.NeedsLogin && r.SharesLogin():
			waiting = append(waiting, r.Name)
		case r.NeedsLogin:
			out["login "+r.ID] = need{r.Name + " needs you", "Sign in on hauth's page.", waitingAlert}
		case r.AsksConsent:
			out["consent "+r.ID] = need{r.Name + " needs you", "Allow Claude's Remote Control on hauth's page.", waitingAlert}
		case r.State == remote.StateRetrying || r.State == remote.StateFailed:
			out["failing "+r.ID] = need{r.Name + " keeps failing", "hauth's page says why.", failingAlert}
		case !r.LoginEndsAt.IsZero() && r.LoginEndsAt.Sub(now) < loginWarning && r.SharesLogin():
			day := r.LoginEndsAt.Format("Jan 2")
			out["ends "+day] = need{"Sign in to Claude before " + day, "Your agents stop when the current sign-in ends.", 0}
		}
	}
	if len(waiting) > 0 {
		title := waiting[0] + " needs you"
		if len(waiting) > 1 {
			title = fmt.Sprintf("%d agents need you", len(waiting))
		}
		out["login"] = need{title, "Sign in to Claude on hauth's page: " + strings.Join(waiting, ", ") + ".", waitingAlert}
	}
	return out
}

// tell sends an alert without holding up what caused it.
func (a *App) tell(n need) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := a.alerts.Send(ctx, n.title, n.text); err != nil {
			a.cfg.Logf("alert: %v", err)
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
		a.tell(need{title: name + " is set up", text: "Open it from hauth's page."})
	case session.StateFailed:
		a.tell(need{title: name + " could not be set up", text: "hauth's page says why, and can try again."})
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
