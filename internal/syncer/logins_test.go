package syncer_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/store"
	"github.com/aslafy-z/hauth/internal/store/file"
	"github.com/aslafy-z/hauth/internal/syncer"
)

// serversAdapter keeps the logins to several servers in one file, a line each:
// "a.com=token". A line that starts with "#" is a setting, and the token
// "keyring" is one that is not in the file.
type serversAdapter struct{ *fakeAdapter }

func newServersAdapter(policy adapter.RefreshPolicy) serversAdapter {
	a := serversAdapter{&fakeAdapter{name: fmt.Sprintf("srv%s%d", policy, adapterSeq.Add(1)), policy: policy}}
	adapter.Register(a)
	return a
}

func (serversAdapter) Logins(_ string, content []byte) map[string]string {
	out := map[string]string{}
	for line := range strings.Lines(string(content)) {
		if name, token, ok := strings.Cut(strings.TrimSpace(line), "="); ok && line[0] != '#' {
			if out[name] = token; token == "keyring" {
				out[name] = adapter.InKeyring
			}
		}
	}
	return out
}

func (a serversAdapter) SetLogins(rel string, content, from []byte, names []string) []byte {
	there := a.Logins(rel, from)
	var out strings.Builder
	for line := range strings.Lines(string(content)) {
		if name, _, _ := strings.Cut(line, "="); line[0] == '#' || !slices.Contains(names, name) {
			out.WriteString(line)
		}
	}
	for _, name := range names {
		if token := there[name]; token != "" {
			out.WriteString(name + "=" + token + "\n")
		}
	}
	return []byte(out.String())
}

// put writes logins as "a.com=1 b.com=2", with settings after "#".
func (ws *workspace) put(t *testing.T, a serversAdapter, logins string) {
	t.Helper()
	ws.writeCreds(t, a.fakeAdapter, lines(logins))
}

func lines(logins string) string {
	if logins == "" {
		return ""
	}
	return strings.ReplaceAll(logins, " ", "\n") + "\n"
}

func (ws *workspace) logins(t *testing.T, a serversAdapter) string {
	t.Helper()
	return flat(ws.readCreds(t, a.fakeAdapter))
}

func flat(content string) string {
	all := strings.Fields(content)
	slices.Sort(all)
	return strings.Join(all, " ")
}

func inStore(t *testing.T, st store.Store, a serversAdapter) string {
	t.Helper()
	b, _, err := st.Get(context.Background(), "alice", a.name)
	if err != nil {
		return ""
	}
	files, err := bundle.Open(b)
	if err != nil {
		t.Fatal(err)
	}
	return flat(string(files[a.Paths()[0]]))
}

// store020 stores logins as hauth 0.2.0 does: the whole file, whatever is there.
func store020(t *testing.T, st store.Store, a serversAdapter, logins string) {
	t.Helper()
	ctx := context.Background()
	_, rev, _ := st.Get(ctx, "alice", a.name)
	files := map[string][]byte{a.Paths()[0]: []byte(lines(logins))}
	b, err := bundle.Build(a.name, "old", files, a.IdentityPaths())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(ctx, "alice", a.name, b, rev); err != nil {
		t.Fatal(err)
	}
}

func (ws *workspace) follow(t *testing.T, a adapter.Adapter) {
	t.Helper()
	time.Sleep(11 * time.Millisecond) // the files are settled
	if err := ws.sync.Follow(context.Background(), a); err != nil {
		t.Errorf("%s: %v", ws.name, err)
	}
}

// What one workspace and the store have after a sync, given what both had when
// they last agreed.
func TestEachLoginOnItsOwn(t *testing.T) {
	const rotating, stable = adapter.RefreshRotating, adapter.RefreshStable
	for _, c := range []struct {
		name                 string
		policy               adapter.RefreshPolicy
		base, here, store    string
		wantHere, wantStored string
		src                  adapter.Source
	}{
		{"nothing changed", rotating, "a=1 b=1", "a=1 b=1", "a=1 b=1", "a=1 b=1", "a=1 b=1", adapter.SourceStore},
		{"both renewed another one", rotating, "a=1 b=1", "a=2 b=1", "a=1 b=2", "a=2 b=2", "a=2 b=2", adapter.SourceStore},
		{"both renewed the same one", rotating, "a=1 b=1", "a=2 b=2", "a=3 b=1", "a=2 b=2", "a=3 b=2", adapter.SourceFileExternal},
		{"someone changed both", stable, "a=1", "a=2", "a=3", "a=2", "a=2", adapter.SourceStore},
		{"new here and there", rotating, "a=1", "a=1 b=1", "a=1 c=1", "a=1 b=1 c=1", "a=1 b=1 c=1", adapter.SourceStore},
		{"the same new one twice", stable, "a=1", "a=1 b=1", "a=1 b=2", "a=1 b=1", "a=1 b=2", adapter.SourceFileExternal},
		{"signed out there", rotating, "a=1 b=1", "a=1 b=1", "a=1", "a=1", "a=1", adapter.SourceStore},
		{"signed out there, renewed here", rotating, "a=1 b=1", "a=1 b=2", "a=1", "a=1", "a=1", adapter.SourceStore},
		{"signed out here by hand", rotating, "a=1 b=1", "a=1", "a=2 b=2", "a=2", "a=2 b=2", adapter.SourceStore},
		{"in the keyring here", stable, "a=1 b=1", "a=keyring b=2", "a=1 b=1", "a=keyring b=2", "a=1 b=2", adapter.SourceFileExternal},
		{"settings here", rotating, "a=1", "#mine a=1", "#other a=2", "#mine a=2", "#other a=2", adapter.SourceStore},
		{"settings go with a login", rotating, "a=1", "#mine a=2 b=1", "#other a=1 b=2", "#mine a=2 b=1", "#mine a=2 b=2", adapter.SourceFileExternal},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newServersAdapter(c.policy)
			st := file.New(t.TempDir())
			one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
			one.put(t, a, c.base)
			if err := one.sync.Adopt(context.Background(), a.name); err != nil {
				t.Fatal(err)
			}
			two.follow(t, a)
			if got := two.logins(t, a); got != c.base {
				t.Fatalf("two starts with %q", got)
			}
			one.put(t, a, c.store)
			for _, server := range []string{"a", "b"} {
				if !strings.Contains(c.store, server) && strings.Contains(c.base, server) {
					if err := one.sync.SignedOut(context.Background(), a.name, server); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := one.sync.PushHarness(context.Background(), a.name, false); err != nil {
				t.Fatal(err)
			}
			if got := inStore(t, st, a); got != c.store {
				t.Fatalf("one stored %q", got)
			}
			two.put(t, a, c.here)
			for range 2 { // the second changes nothing
				two.follow(t, a)
				if got := two.logins(t, a); got != c.wantHere {
					t.Errorf("here: %q, want %q", got, c.wantHere)
				}
				if got := inStore(t, st, a); got != c.wantStored {
					t.Errorf("stored: %q, want %q", got, c.wantStored)
				}
			}
			if src, _ := source.Resolve(a, two.home, two.state); src != c.src {
				t.Errorf("source %v, want %v", src, c.src)
			}
		})
	}
}

// A first sign-in on a page leaves the stored logins to other servers, and
// reaches the workspaces that run.
func TestFirstSignIn(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshStable)
	st := file.New(t.TempDir())
	one, two, three := newWorkspace(t, st, "one"), newWorkspace(t, st, "two"), newWorkspace(t, st, "three")
	three.run(t)
	one.put(t, a, "a=1 b=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	eventually(t, "three has the logins", func() bool { return three.logins(t, a) == "a=1 b=1" })

	// The files of two are its user's until the sign-in.
	two.put(t, a, "b=mine")
	two.follow(t, a)
	held, err := two.sync.Hold(ctx, a.name)
	if err != nil {
		t.Fatal(err)
	}
	two.put(t, a, "b=mine c=1")
	if err := held.SignedIn(ctx, "c"); err != nil {
		t.Fatal(err)
	}
	held.Release()
	if got := inStore(t, st, a); got != "a=1 b=1 c=1" {
		t.Errorf("stored %q", got)
	}
	if got := two.logins(t, a); got != "a=1 b=mine c=1" {
		t.Errorf("two has %q", got)
	}
	two.follow(t, a)
	eventually(t, "three has all", func() bool { return three.logins(t, a) == "a=1 b=1 c=1" })
}

// While a CLI signs in, others renew. It writes back what it read at the start.
func TestSignInWritesBackOldLogins(t *testing.T) {
	ctx := context.Background()
	for _, policy := range []adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable} {
		for _, host := range []string{"c", ""} { // a CLI that does not say where
			a := newServersAdapter(policy)
			st := file.New(t.TempDir())
			one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
			one.put(t, a, "a=1 b=1")
			if err := one.sync.Adopt(ctx, a.name); err != nil {
				t.Fatal(err)
			}
			two.follow(t, a)
			held, err := one.sync.Hold(ctx, a.name)
			if err != nil {
				t.Fatal(err)
			}
			two.put(t, a, "a=2 b=1")
			two.follow(t, a)
			one.follow(t, a)
			if got := one.logins(t, a); got != "a=1 b=1" {
				t.Errorf("the file changed below the CLI: %q", got)
			}
			if err := two.sync.SignedOut(ctx, a.name, "b"); err == nil || !strings.Contains(err.Error(), "still signed in") {
				t.Errorf("signed out, with the login still there: %v", err)
			}
			two.put(t, a, "a=2")
			if err := two.sync.SignedOut(ctx, a.name, "b"); err != nil {
				t.Fatal(err)
			}
			for range 2 { // seen in what it says, then at its end
				one.put(t, a, "a=1 b=1 c=1")
				if err := held.SignedIn(ctx, host); err != nil {
					t.Fatal(err)
				}
				if got := one.logins(t, a); got != "a=2 c=1" {
					t.Errorf("%s, %q: one has %q", policy, host, got)
				}
				if got := inStore(t, st, a); got != "a=2 c=1" {
					t.Errorf("%s, %q: stored %q", policy, host, got)
				}
			}
			held.Release()
		}
	}
}

// Whatever the order in which workspaces look at the store, no renewal is lost:
// a token works once, so only who has the newest one can renew it.
func TestNoRenewalIsLost(t *testing.T) {
	ctx := context.Background()
	servers := []string{"a", "b", "c"}
	for seed := range uint64(100) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		old := seed%2 == 1 // one more workspace still runs hauth 0.2.0
		a := newServersAdapter(adapter.RefreshRotating)
		inner := file.New(t.TempDir())
		st := &moving{Store: inner}
		var all []*workspace
		for i := range 3 {
			all = append(all, newWorkspace(t, st, fmt.Sprint("ws", i)))
		}
		newest := map[string]string{"a": "0", "b": "0", "c": "0"}
		file := func(logins map[string]string) string {
			var out []string
			for name, token := range logins {
				out = append(out, name+"="+token)
			}
			slices.Sort(out)
			return strings.Join(out, " ")
		}
		read := func(ws *workspace) map[string]string {
			out := map[string]string{}
			for _, login := range strings.Fields(ws.logins(t, a)) {
				name, token, _ := strings.Cut(login, "=")
				out[name] = token
			}
			return out
		}
		all[0].put(t, a, file(newest))
		if err := all[0].sync.Adopt(ctx, a.name); err != nil {
			t.Fatal(err)
		}
		snapshot := file(newest)
		var did []string
		token := 0
		renew := func(ws *workspace) {
			server := servers[rnd.IntN(len(servers))]
			if has := read(ws); has[server] == newest[server] {
				token++
				has[server] = fmt.Sprint(token)
				newest[server] = has[server]
				ws.put(t, a, file(has))
				did = append(did, fmt.Sprintf("%s renews %s=%s", ws.name, server, has[server]))
			}
		}
		// The store fails now and then, or hauth is killed there, or a CLI renews
		// a login while the one before is being stored.
		sync := func(ws *workspace, trouble int) {
			did = append(did, fmt.Sprintf("%s syncs, trouble %d", ws.name, trouble))
			switch trouble {
			case 1:
				st.before = func() error { return errDown }
			case 2:
				st.after = func() error { renew(ws); return nil }
			case 3:
				st.after = func() error { renew(ws); return errDown }
			}
			_, err := ws.sync.PushHarness(ctx, a.name, false)
			if err != nil && (trouble == 0 || !errors.Is(err, errDown)) {
				t.Fatal(err)
			}
			st.before, st.after = nil, nil
		}
		// A CLI that signs in writes the other logins as it read them at the
		// start. Several workspaces may be at it.
		type signIn struct {
			held   *syncer.Held
			has    map[string]string
			server string
		}
		open := map[*workspace]signIn{}
		start := func(ws *workspace) {
			held, err := ws.sync.Hold(ctx, a.name)
			if err != nil {
				t.Fatal(err)
			}
			open[ws] = signIn{held, read(ws), servers[rnd.IntN(len(servers))]}
			did = append(did, ws.name+" starts to sign in")
		}
		end := func(ws *workspace) {
			in := open[ws]
			delete(open, ws)
			token++
			in.has[in.server] = fmt.Sprint(token)
			newest[in.server] = in.has[in.server]
			did = append(did, fmt.Sprintf("%s signs in %s=%d", ws.name, in.server, token))
			for range 1 + rnd.IntN(2) {
				ws.put(t, a, file(in.has))
				if err := in.held.SignedIn(ctx, in.server); err != nil {
					t.Fatal(err)
				}
			}
			in.held.Release()
		}
		for range 40 {
			ws := all[rnd.IntN(len(all))]
			what := rnd.IntN(5)
			if _, busy := open[ws]; busy && what < 3 {
				continue
			}
			switch what {
			case 0, 1:
				trouble := rnd.IntN(8)
				if old && trouble == 3 {
					trouble = 0 // 0.2.0 forgets what a killed one had stored
				}
				sync(ws, trouble)
			case 2:
				renew(ws)
			case 3:
				if old {
					continue // 0.2.0 forgets who knew what
				}
				if _, busy := open[ws]; busy {
					end(ws)
				} else {
					start(ws)
				}
			case 4:
				if !old {
					continue
				}
				if rnd.IntN(2) == 0 {
					snapshot = inStore(t, inner, a)
					did = append(did, "0.2.0 starts with "+snapshot)
				} else {
					store020(t, inner, a, snapshot)
					did = append(did, "0.2.0 stores "+snapshot)
				}
			}
		}
		for _, ws := range all {
			if _, busy := open[ws]; busy {
				end(ws)
			}
		}
		for range 3 {
			for _, ws := range all {
				sync(ws, 0)
			}
		}
		for _, ws := range all {
			if got := ws.logins(t, a); got != file(newest) {
				t.Fatalf("seed %d: %s has %q, want %q\n%s", seed, ws.name, got, file(newest), strings.Join(did, "\n"))
			}
		}
		if got := inStore(t, st, a); got != file(newest) {
			t.Fatalf("seed %d: stored %q, want %q\n%s", seed, got, file(newest), strings.Join(did, "\n"))
		}
	}
}

// A sign-out from the store leaves the login of a workspace that renewed it,
// which takes the next sign-in all the same.
func TestNextSignInAfterADeletion(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, a, "a=1 b=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.follow(t, a)
	if err := one.sync.DeleteHarness(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.put(t, a, "a=2 b=1")
	for range 2 {
		two.follow(t, a)
	}
	if got := inStore(t, st, a); got != "" || two.logins(t, a) != "a=2 b=1" {
		t.Errorf("stored %q, two has %q", got, two.logins(t, a))
	}
	one.put(t, a, "a=3")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.follow(t, a)
	if got := two.logins(t, a); got != "a=3" {
		t.Errorf("two has %q", got)
	}
}

// The last sign-out of a server deletes what is stored.
func TestLastSignOutDeletes(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one := newWorkspace(t, st, "one")
	one.put(t, a, "a=1 b=keyring")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	if got := inStore(t, st, a); got != "a=1" {
		t.Errorf("stored %q", got)
	}
	one.put(t, a, "b=keyring")
	if err := one.sync.SignedOut(ctx, a.name, "a"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Get(ctx, "alice", a.name); err != store.ErrDeleted {
		t.Errorf("got %v", err)
	}
	if err := one.sync.Adopt(ctx, a.name); err == nil {
		t.Error("a login in the keyring was stored")
	}
}

// The record of hauth 0.2.0 says which files it left, not which logins.
func TestRecordOf020(t *testing.T) {
	for _, c := range []struct{ record, here, store, wantHere, wantStored string }{
		{"a=1 b=1", "a=1 b=1", "a=1 b=2", "a=1 b=2", "a=1 b=2"}, // renewed elsewhere
		{"a=1 b=1", "a=1 b=2", "a=1 b=1", "a=1 b=2", "a=1 b=2"}, // renewed here
		{"a=1 b=1", "a=1 b=2", "a=2 b=1", "a=1 b=2", "a=2 b=1"}, // both: unknown
		{"a=1", "a=1", "", "a=1", ""},                           // its store is gone
		{"a=1", "#here a=1", "a=1", "#here a=1", "a=1"},         // a setting
		{"a=1", "", "a=1", "", "a=1"},                           // signed out by hand
		{"a=1 b=1", "a=1 b=1", "a=1", "a=1 b=1", "a=1 b=1"},     // it stores old files
		{"a=1", "a=mine", "a=1 b=1", "a=mine b=1", "a=1 b=1"},   // signed in by hand
	} {
		a := newServersAdapter(adapter.RefreshRotating)
		st := file.New(t.TempDir())
		one := newWorkspace(t, st, "one")
		b, err := bundle.Build(a.name, "one", map[string][]byte{a.Paths()[0]: []byte(lines(c.record))}, a.IdentityPaths())
		if err != nil {
			t.Fatal(err)
		}
		if err := source.SaveRestored(one.state, source.Record{Manifest: b.Manifest}); err != nil {
			t.Fatal(err)
		}
		if c.store != "" {
			store020(t, st, a, c.store)
		}
		one.put(t, a, c.here)
		if c.here == "" {
			if err := os.Remove(one.credPath(a.fakeAdapter)); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			one.follow(t, a)
		}
		if here, stored := one.logins(t, a), inStore(t, st, a); here != c.wantHere || stored != c.wantStored {
			t.Errorf("%+v: here %q, stored %q", c, here, stored)
		}
	}
}

// A server signed out by hand stays so, and is no reason to miss a sign-in to
// another one.
func TestOneSignedOutByHand(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, a, "a=1 b=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.follow(t, a)
	for _, c := range []struct{ two, one, want string }{
		{"a=1", "a=2 b=2", "a=2"},                 // b by hand
		{"#nobody", "a=3 b=2 c=1", "#nobody c=1"}, // then a: nothing is left
		{"c=1", "a=3 b=2 c=2", "c=2"},             // c follows, the others stay away
		{"c=2 b=9", "a=4 b=2 c=2", "b=9 c=2"},     // signed in again by hand: another b
	} {
		two.put(t, a, c.two)
		two.follow(t, a)
		one.put(t, a, c.one)
		one.push(t, a.name, true)
		two.follow(t, a)
		if got := two.logins(t, a); got != c.want {
			t.Errorf("%+v: two has %q", c, got)
		}
		one.follow(t, a)
	}
}

// The last server signed out elsewhere leaves nothing here, by no hand of the
// user of this workspace: the next sign-in is for here too.
func TestSignedOutElsewhereThenIn(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, a, "a=1 b=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.follow(t, a)
	two.put(t, a, "a=1") // b by hand
	two.follow(t, a)
	one.put(t, a, "b=1")
	if err := one.sync.SignedOut(ctx, a.name, "a"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		two.follow(t, a)
	}
	if got := two.logins(t, a); got != "" {
		t.Errorf("two has %q", got)
	}
	one.put(t, a, "a=2 b=1")
	one.push(t, a.name, true)
	two.follow(t, a)
	if got := two.logins(t, a); got != "a=2" {
		t.Errorf("two has %q", got)
	}
}

// brokenStore refuses to store as long as it is told to, and calls meanwhile
// once before it stores.
type brokenStore struct {
	store.Store
	broken    bool
	meanwhile func()
}

func (s *brokenStore) Put(ctx context.Context, user, harness string, b bundle.Bundle, rev string) (string, error) {
	if s.broken {
		return "", errors.New("no space left on device")
	}
	if do := s.meanwhile; do != nil {
		s.meanwhile = nil
		do()
	}
	return s.Store.Put(ctx, user, harness, b, rev)
}

// A first sign-in that cannot be stored is stored later, by itself.
func TestFirstSignInWithoutStore(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := &brokenStore{Store: file.New(t.TempDir()), broken: true}
	one := newWorkspace(t, st, "one")
	held, err := one.sync.Hold(ctx, a.name)
	if err != nil {
		t.Fatal(err)
	}
	one.put(t, a, "a=1")
	if err := held.SignedIn(ctx, "a"); err == nil {
		t.Error("no error")
	}
	held.Release()
	st.broken = false
	one.follow(t, a)
	if got := inStore(t, st, a); got != "a=1" {
		t.Errorf("stored %q", got)
	}
}

// A renewal that was not stored does not hold on to a login that someone
// replaced meanwhile.
func TestSignInEndsOlderRenewals(t *testing.T) {
	ctx := context.Background()
	for policy, want := range map[adapter.RefreshPolicy]string{adapter.RefreshRotating: "a=3", adapter.RefreshStable: "a=2"} {
		a := newServersAdapter(policy)
		st := file.New(t.TempDir())
		one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
		one.put(t, a, "a=1")
		if err := one.sync.Adopt(ctx, a.name); err != nil {
			t.Fatal(err)
		}
		two.follow(t, a)
		two.put(t, a, "a=2") // and its machine stops
		one.put(t, a, "a=3")
		if err := one.sync.Adopt(ctx, a.name); err != nil {
			t.Fatal(err)
		}
		two.follow(t, a)
		one.follow(t, a)
		if one.logins(t, a) != want || two.logins(t, a) != want {
			t.Errorf("%s: one has %q, two %q", policy, one.logins(t, a), two.logins(t, a))
		}
	}
}

// Settings that are gone or half written here stay in the store.
func TestMissingSettingsStayStored(t *testing.T) {
	ctx := context.Background()
	a := newSettledAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.write(t, a.token("t"), "v1")
	one.write(t, a.settings(), "s")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(one.home, a.settings())); err != nil {
		t.Fatal(err)
	}
	one.write(t, a.token("t"), "v2")
	one.push(t, a.name, true)
	two.follow(t, a)
	if two.read(a.token("t")) != "v2" || two.read(a.settings()) != "s" {
		t.Errorf("two has %q, settings %q", two.read(a.token("t")), two.read(a.settings()))
	}
}

// What changes in the store or in the files while a sync runs is not lost.
func TestChangesDuringASync(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := &brokenStore{Store: file.New(t.TempDir())}
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, a, "a=1 b=1 c=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.follow(t, a)
	two.put(t, a, "a=1 b=2 c=1")
	st.meanwhile = func() { // another workspace stores its own
		one.put(t, a, "a=2 b=1 c=1")
		one.push(t, a.name, true)
	}
	two.push(t, a.name, true)
	if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=2 b=2 c=1" || stored != here {
		t.Errorf("the store moved: here %q, stored %q", here, stored)
	}

	one.follow(t, a)
	one.put(t, a, "a=3 b=2 c=1")
	one.push(t, a.name, true)
	two.put(t, a, "a=2 b=3 c=1")
	st.meanwhile = func() { two.put(t, a, "a=2 b=3 c=2") } // the CLI renews once more
	two.push(t, a.name, true)
	if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=3 b=3 c=2" || stored != here {
		t.Errorf("the files moved: here %q, stored %q", here, stored)
	}
}

// A CLI that signs in to a server from a terminal writes back the other logins
// as it read them.
func TestTerminalWritesBackOldLogins(t *testing.T) {
	ctx := context.Background()
	for policy, want := range map[adapter.RefreshPolicy]string{
		adapter.RefreshRotating: "a=2 b=1", // the old token no longer works
		adapter.RefreshStable:   "a=1 b=1", // someone may want it back
	} {
		a := newServersAdapter(policy)
		st := file.New(t.TempDir())
		one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
		one.put(t, a, "a=1")
		if err := one.sync.Adopt(ctx, a.name); err != nil {
			t.Fatal(err)
		}
		two.follow(t, a)
		one.put(t, a, "a=2")
		one.push(t, a.name, true)
		two.follow(t, a)
		two.put(t, a, "a=1 b=1")
		two.follow(t, a)
		if here, stored := two.logins(t, a), inStore(t, st, a); here != want || stored != want {
			t.Errorf("%s: here %q, stored %q", policy, here, stored)
		}
	}
}

// A file that a CLI still writes is left alone, unless nothing changed in it.
func TestUnsettledFiles(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, a, "a=1 b=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.follow(t, a)
	writing := func() {
		t.Helper()
		soon := time.Now().Add(time.Hour)
		if err := os.Chtimes(two.credPath(a.fakeAdapter), soon, soon); err != nil {
			t.Fatal(err)
		}
	}
	writing()
	one.put(t, a, "a=2 b=1")
	one.push(t, a.name, true)
	two.follow(t, a)
	if got := two.logins(t, a); got != "a=2 b=1" {
		t.Errorf("two does not follow: %q", got)
	}
	two.put(t, a, "a=2 b=2")
	writing()
	two.follow(t, a)
	if got := inStore(t, st, a); got != "a=2 b=1" {
		t.Errorf("stored too early: %q", got)
	}
}

// A new workspace gets the settings with its first logins, but no login that
// hauth 0.2.0 stored without its token.
func TestFirstLoginsOfAWorkspace(t *testing.T) {
	a := newServersAdapter(adapter.RefreshStable)
	st := file.New(t.TempDir())
	one := newWorkspace(t, st, "one")
	store020(t, st, a, "#setting a=keyring b=1")
	one.follow(t, a)
	if got := one.logins(t, a); got != "#setting b=1" {
		t.Errorf("one has %q", got)
	}
}

// Settings do not go in the store from beside a login that is not stored.
func TestSettingsOfAnotherLogin(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, a, "a=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.follow(t, a)
	one.put(t, a, "a=2")
	one.push(t, a.name, true)
	two.put(t, a, "#mine a=3")
	two.push(t, a.name, false)
	if got := inStore(t, st, a); got != "a=2" {
		t.Errorf("stored %q", got)
	}
}

// envAdapter takes its login from the environment when it is there.
type envAdapter struct{ serversAdapter }

func (envAdapter) EnvAuth() []adapter.EnvAuthSpec {
	return []adapter.EnvAuthSpec{{Var: "HAUTH_TEST_LOGIN"}}
}

func TestEnvironmentIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	inner := serversAdapter{&fakeAdapter{name: fmt.Sprint("env", adapterSeq.Add(1)), policy: adapter.RefreshRotating}}
	a := envAdapter{inner}
	adapter.Register(a)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, inner, "a=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HAUTH_TEST_LOGIN", "x")
	two.follow(t, a)
	if err := two.sync.RestoreAll(ctx); err != nil || two.logins(t, inner) != "" {
		t.Errorf("two has %q, %v", two.logins(t, inner), err)
	}
	one.put(t, inner, "a=2")
	one.push(t, a.name, false)
	if err := one.sync.Adopt(ctx, a.name); err != nil || inStore(t, st, inner) != "a=2" {
		t.Errorf("stored %q, %v", inStore(t, st, inner), err)
	}
}

// stuckAdapter has files that it cannot change.
type stuckAdapter struct{ serversAdapter }

func (stuckAdapter) SetLogins(_ string, content, _ []byte, _ []string) []byte { return content }

func TestFilesThatDoNotMerge(t *testing.T) {
	ctx := context.Background()
	inner := serversAdapter{&fakeAdapter{name: fmt.Sprint("stuck", adapterSeq.Add(1)), policy: adapter.RefreshRotating}}
	a := stuckAdapter{inner}
	adapter.Register(a)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, inner, "a=1 b=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	two.follow(t, a)
	one.put(t, inner, "a=2 b=1")
	one.push(t, a.name, true)
	time.Sleep(11 * time.Millisecond)
	for name, here := range map[string]string{"to take": "a=1 b=1", "to store too": "a=1 b=2"} {
		two.put(t, inner, here)
		time.Sleep(11 * time.Millisecond)
		if err := two.sync.Follow(ctx, a); err == nil {
			t.Errorf("%s: no error", name)
		}
		if got := two.logins(t, inner); got != here || inStore(t, st, inner) != "a=2 b=1" {
			t.Errorf("%s: here %q, stored %q", name, got, inStore(t, st, inner))
		}
	}
}

// A stored bundle that cannot be read is an error, until someone signs in.
func TestUnreadableBundle(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	root := t.TempDir()
	st := file.New(root)
	one := newWorkspace(t, st, "one")
	one.put(t, a, "a=1 b=1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "alice", a.name, "bundle.tar.gz"), []byte("oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := one.sync.Follow(ctx, a); err == nil {
		t.Error("no error")
	}
	if got := one.logins(t, a); got != "a=1 b=1" {
		t.Errorf("one has %q", got)
	}
	held, _ := one.sync.Hold(ctx, a.name)
	one.put(t, a, "a=2 b=1")
	if err := held.SignedIn(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	held.Release()
	if got := inStore(t, st, a); got != "a=2 b=1" {
		t.Errorf("stored %q", got)
	}
}
