package app

import (
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/fake"
	"github.com/aslafy-z/hauth/internal/remote"
)

func TestWatch(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	agent := func(name string, change func(*remote.Remote)) remote.Remote {
		r := remote.Remote{ID: "claude-" + name, Name: name, Place: remote.PlaceContainer, State: remote.StateRunning}
		change(&r)
		return r
	}
	ok := func(*remote.Remote) {}
	signedOut := func(r *remote.Remote) { r.State, r.NeedsLogin = remote.StateRetrying, true }
	failing := func(r *remote.Remote) { r.State = remote.StateRetrying }
	stopped := func(r *remote.Remote) { r.State = remote.StateStopped }
	endsSoon := func(r *remote.Remote) { r.LoginEndsAt = now.Add(48 * time.Hour) }

	unreachable := false
	// run polls every 15 seconds, as the page's server does.
	run := func(w *watch, minutes int, list func(tick int) []remote.Remote) string {
		var titles []string
		for i := range minutes * 4 {
			now = now.Add(15 * time.Second)
			for key, n := range w.due(list(i), now) {
				w.settle(key, !unreachable)
				if !unreachable {
					titles = append(titles, n.title)
				}
			}
		}
		return strings.Join(titles, "; ")
	}
	always := func(list ...remote.Remote) func(int) []remote.Remote {
		return func(int) []remote.Remote { return list }
	}

	w := &watch{}
	if got := run(w, 10, always(agent("a", ok), agent("b", stopped))); got != "" {
		t.Errorf("nothing wrong: %s", got)
	}
	if got := run(w, 1, always(agent("a", signedOut))); got != "" {
		t.Errorf("while its owner signs in: %s", got)
	}
	if got := run(w, 60, always(agent("a", signedOut), agent("b", signedOut))); got != "2 agents need you" {
		t.Errorf("signed out for long: %s", got)
	}
	if got := run(w, 60, always(agent("a", ok), agent("b", ok))); got != "" {
		t.Errorf("signed in: %s", got)
	}
	if got := run(w, 10, always(agent("a", signedOut))); got != "a needs you" {
		t.Errorf("signed out again: %s", got)
	}
	// Each new try looks like it runs.
	flapping := func(i int) []remote.Remote {
		if i%6 == 0 {
			return always(agent("shop", ok))(i)
		}
		return always(agent("shop", failing))(i)
	}
	if got := run(&watch{}, 60, flapping); got != "shop keeps failing" {
		t.Errorf("failing: %s", got)
	}
	// So does one that builds its image for minutes before it fails.
	slow := func(i int) []remote.Remote {
		if i%26 < 20 {
			return always(agent("shop", ok))(i)
		}
		return always(agent("shop", failing))(i)
	}
	if got := run(&watch{}, 60, slow); got != "shop keeps failing" {
		t.Errorf("failing slowly: %s", got)
	}
	// A network that is down takes the agents and the alert with it.
	w, unreachable = &watch{}, true
	if got := run(w, 10, always(agent("shop", failing))); got != "" {
		t.Errorf("no network: %s", got)
	}
	unreachable = false
	if got := run(w, 60, always(agent("shop", failing))); got != "shop keeps failing" {
		t.Errorf("network back: %s", got)
	}
	// Its owner acts, it holds for four minutes, then fails again.
	run(w, 1, always(agent("shop", ok)))
	w.forget("claude-shop")
	run(w, 3, always(agent("shop", ok)))
	if got := run(w, 60, always(agent("shop", failing))); got != "shop keeps failing" {
		t.Errorf("a repair that did not hold: %s", got)
	}
	// While hauth answers Claude for one agent, the others wait their turn.
	inTurn := func(r *remote.Remote) { r.State, r.Starting = remote.StateRetrying, true }
	if got := run(&watch{}, 20, always(agent("a", inTurn))); got != "" {
		t.Errorf("about to be answered: %s", got)
	}
	if got := run(&watch{}, 60, always(agent("a", endsSoon), agent("b", endsSoon))); got != "Sign in to Claude before Jan 12" {
		t.Errorf("sign-in about to end: %s", got)
	}
}

// Agents of the host share the sign-in of their CLI.
func TestSignedOutHost(t *testing.T) {
	list := []remote.Remote{
		{ID: "claude-a", Name: "a", Harness: "claude", Place: remote.PlaceHost, State: remote.StateRetrying, NeedsLogin: true},
		{ID: "claude-b", Name: "b", Harness: "claude", Place: remote.PlaceHost, State: remote.StateRetrying, NeedsLogin: true},
		{ID: "codex", Name: "codex", Harness: "codex", Place: remote.PlaceHost, State: remote.StateRetrying, NeedsLogin: true},
	}
	got := needsOf(list, time.Now())
	if len(got) != 2 || got["login claude"].title != "2 agents need you" || got["login claude"].text != "Sign in to Claude on hauth's page: a, b." {
		t.Errorf("claude: %+v", got)
	}
	if n := got["login codex"]; n.title != "Codex needs you" || n.text != "Sign in to Codex on hauth's page." {
		t.Errorf("codex: %+v", n)
	}
}

func TestWithLogins(t *testing.T) {
	if _, ok := adapter.Get("fake"); !ok {
		adapter.Register(fake.New(common.Config{Home: t.TempDir(), StateDir: t.TempDir()}, "/nonexistent/fakecli"))
	}
	a := newApp(t, Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf})
	ad, _ := adapter.Get("fake")
	needs := func(st adapter.Status, r remote.Remote) bool {
		a.status["fake"] = cachedStatus{st: st, of: a.whatIsHere(ad), at: time.Now()}
		list := []remote.Remote{r}
		got := a.withLogins(t.Context(), list)[0].NeedsLogin
		if list[0].NeedsLogin {
			t.Error("it changed the caller's list")
		}
		return got
	}
	none, expired := adapter.Status{Source: adapter.SourceNone}, adapter.Status{Source: adapter.SourceEnv, Valid: adapter.ValidityInvalid}
	down := remote.Remote{Harness: "fake", Place: remote.PlaceHost, State: remote.StateRetrying}
	if !needs(none, down) || !needs(expired, down) {
		t.Error("a signed-out CLI went unnoticed")
	}
	if needs(adapter.Status{Source: adapter.SourceEnv}, down) {
		t.Error("it is signed in: it fails for another reason")
	}
	up := down
	up.State = remote.StateRunning
	sandboxed := down
	sandboxed.Place = remote.PlaceContainer
	if needs(none, up) || needs(none, sandboxed) {
		t.Error("only agents of the host that are down depend on this sign-in")
	}
}
