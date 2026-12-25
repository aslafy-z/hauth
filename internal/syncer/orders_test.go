package syncer_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/store/file"
	"github.com/aslafy-z/hauth/internal/syncer"
)

// world is a few workspaces with one store, and what a user expects of them.
type world struct {
	t      *testing.T
	a      serversAdapter
	rnd    *rand.Rand
	root   string
	st     *moving
	all    []*workspace
	did    []string
	token  int
	newest map[string]string // by server, "" when signed out
	// alive has the tokens since the last sign-in to their server.
	alive map[string]bool
	// away has the servers that a workspace may stay signed out of.
	away map[*workspace]map[string]bool
	open map[*workspace]*signIn
	// behind has the workspaces that did not look at the store since it was lost.
	behind map[*workspace]bool
}

// signIn is a CLI that signs in. It writes at its end the logins that it read at
// its start.
type signIn struct {
	held   *syncer.Held
	has    map[string]string
	server string
}

func newWorld(t *testing.T, seed uint64, policy adapter.RefreshPolicy) *world {
	w := &world{t: t, a: newServersAdapter(policy), rnd: rand.New(rand.NewPCG(seed, 2)), root: t.TempDir(),
		newest: map[string]string{}, alive: map[string]bool{}, away: map[*workspace]map[string]bool{}, open: map[*workspace]*signIn{}, behind: map[*workspace]bool{}}
	w.st = &moving{Store: file.New(w.root)}
	for i := range 3 {
		ws := newWorkspace(t, w.st, fmt.Sprint("ws", i))
		w.all, w.away[ws] = append(w.all, ws), map[string]bool{}
	}
	return w
}

func (w *world) say(format string, args ...any) { w.did = append(w.did, fmt.Sprintf(format, args...)) }

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatalf("%v\n%s", err, strings.Join(w.did, "\n"))
	}
}

func parse(logins string) map[string]string {
	out := map[string]string{}
	for _, login := range strings.Fields(logins) {
		if name, token, ok := strings.Cut(login, "="); ok {
			out[name] = token
		}
	}
	return out
}

func (w *world) has(ws *workspace) map[string]string { return parse(ws.logins(w.t, w.a)) }

func (w *world) write(ws *workspace, logins map[string]string) {
	out := []string{"#settings"} // no file, or an empty one, is a lost one
	for _, name := range slices.Sorted(maps.Keys(logins)) {
		out = append(out, name+"="+logins[name])
	}
	ws.put(w.t, w.a, strings.Join(out, " "))
}

func (w *world) next() string {
	w.token++
	return fmt.Sprint(w.token)
}

// sync looks at the store, which may fail before or after a change.
func (w *world) sync(ws *workspace, trouble int) {
	w.trouble(trouble, func() error {
		_, err := ws.sync.PushHarness(context.Background(), w.a.name, false)
		if err == nil {
			delete(w.behind, ws)
		}
		return err
	})
}

func (w *world) trouble(kind int, do func() error) (failed bool) {
	w.t.Helper()
	fail := func() error { failed = true; return errDown }
	switch kind {
	case 1:
		w.st.before = fail
	case 2:
		w.st.after = fail
	}
	err := do()
	w.st.before, w.st.after = nil, nil
	if !failed || !errors.Is(err, errDown) {
		w.must(err)
	}
	return failed
}

// signedIn is a new login to a server, whatever came before.
func (w *world) signedIn(server string) string {
	w.signedOut(server)
	token := w.next()
	w.newest[server], w.alive[server+token] = token, true
	return token
}

func (w *world) signedOut(server string) {
	maps.DeleteFunc(w.alive, func(login string, _ bool) bool { return strings.HasPrefix(login, server) })
	w.newest[server] = ""
}

func (w *world) start(ws *workspace) {
	held, err := ws.sync.Hold(context.Background(), w.a.name)
	w.must(err)
	w.open[ws] = &signIn{held, w.has(ws), w.server()}
	w.say("%s starts to sign in to %s", ws.name, w.open[ws].server)
}

func (w *world) end(ws *workspace) {
	in := w.open[ws]
	delete(w.open, ws)
	in.has[in.server] = w.signedIn(in.server)
	w.say("%s signs in: %s=%s", ws.name, in.server, in.has[in.server])
	delete(w.away[ws], in.server)
	for range 1 + w.rnd.IntN(2) {
		w.write(ws, in.has)
		w.must(in.held.SignedIn(context.Background(), in.server))
	}
	in.held.Release()
}

func (w *world) server() string { return []string{"a", "b", "c"}[w.rnd.IntN(3)] }

// step does one thing that a user, a CLI or bad luck does.
func (w *world) step() {
	ctx := context.Background()
	ws := w.all[w.rnd.IntN(len(w.all))]
	if w.open[ws] != nil {
		if w.rnd.IntN(3) == 0 {
			w.end(ws)
		}
		return
	}
	has, server := w.has(ws), w.server()
	switch what := w.rnd.IntN(20); {
	case what < 8:
		trouble := max(0, w.rnd.IntN(8)-5)
		w.say("%s syncs, trouble %d", ws.name, trouble)
		w.sync(ws, trouble)
	case what < 12: // a CLI renews a login, maybe one that someone signed out of
		token := has[server]
		if w.a.policy == adapter.RefreshStable || token == "" || w.alive[server+token] && w.newest[server] != token {
			return
		}
		has[server] = w.next()
		if w.newest[server] == token {
			w.newest[server], w.alive[server+has[server]] = has[server], true
		}
		w.say("%s renews %s=%s to %s", ws.name, server, token, has[server])
		w.write(ws, has)
		if len(w.behind) > 0 {
			w.sync(ws, 0) // a sign-in elsewhere could not know what this came from
		}
	case what < 14:
		w.start(ws)
	case what < 16: // the page signs out of one server, or of all
		w.sync(ws, 0)
		has = w.has(ws)
		out := []string{server}
		all := w.rnd.IntN(3) == 0
		if all {
			out = slices.Sorted(maps.Keys(has))
		}
		if has[out0(out)] == "" {
			return
		}
		w.must(ws.sync.Leave(ctx, w.a.name, out...))
		for _, server := range out {
			delete(has, server)
			w.signedOut(server)
		}
		w.write(ws, has)
		failed := w.trouble(max(0, w.rnd.IntN(6)-3), func() error {
			if all {
				return ws.sync.SignedOutOfAll(ctx, w.a.name, out...)
			}
			return ws.sync.SignedOut(ctx, w.a.name, server)
		})
		w.say("%s signs out of %v, failed %v", ws.name, out, failed)
		for _, server := range []string{"a", "b", "c"} {
			if all || failed && slices.Contains(out, server) {
				w.away[ws][server] = true
			}
		}
	case what == 16: // the CLI signs out in a terminal
		if has[server] == "" {
			return
		}
		w.sync(ws, 0)
		has = w.has(ws)
		delete(has, server)
		w.say("%s signs out of %s by hand", ws.name, server)
		w.away[ws][server] = true
		w.write(ws, has)
	case what == 17: // the CLI signs in in a terminal
		w.sync(ws, 0)
		has = w.has(ws)
		if _, managed := source.LoadRestored(ws.state, w.a.name); !managed || w.newest[server] != "" || has[server] != "" {
			return // a first login that hauth did not get is not for the store
		}
		if parse(inStore(w.t, w.st, w.a))[server] != "" {
			return // a sign-out that the store has yet to hear of takes it for a renewal
		}
		has[server] = w.signedIn(server)
		w.say("%s signs in by hand: %s=%s", ws.name, server, has[server])
		delete(w.away[ws], server)
		w.write(ws, has)
		w.sync(ws, 0)
	case what == 18: // the volume of the store is replaced by an empty one
		if len(w.open) > 0 || w.rnd.IntN(3) > 0 {
			return
		}
		w.settle()
		w.must(os.RemoveAll(filepath.Join(w.root, "alice")))
		w.say("the store is lost")
		for _, ws := range w.all {
			w.behind[ws] = true
		}
		left := map[string]bool{}
		for _, ws := range w.all {
			for server, token := range w.has(ws) {
				left[server+token] = true
			}
		}
		for server, token := range w.newest {
			if !left[server+token] {
				w.signedOut(server)
			}
		}
	case what == 19: // hauth store delete
		if inStore(w.t, w.st, w.a) == "" || w.rnd.IntN(3) > 0 {
			return
		}
		w.sync(ws, 0)
		if inStore(w.t, w.st, w.a) == "" {
			return
		}
		w.must(ws.sync.DeleteHarness(ctx, w.a.name))
		w.say("%s deletes what is stored", ws.name)
		for server := range w.newest {
			w.signedOut(server)
		}
	}
}

func out0(out []string) string {
	if len(out) == 0 {
		return ""
	}
	return out[0]
}

func (w *world) settle() {
	for range 3 {
		for _, ws := range w.all {
			w.sync(ws, 0)
		}
	}
}

// Whatever happens in whatever order, the store ends up with the newest login to
// each server that nobody signed out of, and so do the workspaces.
func TestLastWordCounts(t *testing.T) {
	for seed := range uint64(150) {
		w := newWorld(t, seed, []adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable}[seed%3/2])
		w.start(w.all[0])
		w.end(w.all[0])
		for range 50 {
			w.step()
		}
		for _, ws := range w.all {
			if w.open[ws] != nil {
				w.end(ws)
			}
		}
		w.settle()
		// One more sign-in, since a lost store waits for a change.
		w.start(w.all[0])
		w.open[w.all[0]].server = "z"
		w.end(w.all[0])
		w.settle()

		want := map[string]string{}
		for server, token := range w.newest {
			if token != "" {
				want[server] = token
			}
		}
		if got := parse(inStore(t, w.st, w.a)); !maps.Equal(got, want) {
			t.Fatalf("seed %d: stored %v, want %v\n%s", seed, got, want, strings.Join(w.did, "\n"))
		}
		for _, ws := range w.all {
			got := w.has(ws)
			for server := range w.away[ws] {
				if got[server] == "" && want[server] != "" {
					got[server] = want[server]
				}
			}
			if !maps.Equal(got, want) {
				t.Fatalf("seed %d: %s has %v, want %v\n%s", seed, ws.name, got, want, strings.Join(w.did, "\n"))
			}
		}
	}
}
