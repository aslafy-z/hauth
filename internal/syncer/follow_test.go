package syncer_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/store"
	"github.com/aslafy-z/hauth/internal/store/file"
	"github.com/aslafy-z/hauth/internal/syncer"
)

// run starts the loop of ws and returns what stops it and waits for its end.
func (ws *workspace) run(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := ws.sync.Run(ctx); err != nil {
			t.Errorf("%s: %v", ws.name, err)
		}
	}()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("%s does not stop", ws.name)
		}
	}
	t.Cleanup(stop)
	return stop
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

// runs is run, and returns once the loop has compared everything.
func (ws *workspace) runs(t *testing.T, st store.Store) (stop func()) {
	t.Helper()
	other := newFakeAdapter(adapter.RefreshStable)
	ws.writeCreds(t, other, "v1")
	if err := ws.sync.Adopt(context.Background(), other.Name()); err != nil {
		t.Fatal(err)
	}
	ws.writeCreds(t, other, "v2")
	stop = ws.run(t)
	eventually(t, "the loop runs", func() bool {
		_, rev, _ := st.Get(context.Background(), "alice", other.Name())
		return rev == "2"
	})
	return stop
}

// A login that a CLI renews in one workspace reaches the others: the one
// they have no longer works.
func TestWorkspacesFollowEachOther(t *testing.T) {
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.writeCreds(t, fa, "v1")
	if err := one.sync.Adopt(context.Background(), fa.Name()); err != nil {
		t.Fatal(err)
	}
	one.run(t)
	two.run(t)
	eventually(t, "two has the login", func() bool { return two.readCreds(t, fa) == "v1" })

	one.writeCreds(t, fa, "v2")
	eventually(t, "two follows one", func() bool { return two.readCreds(t, fa) == "v2" })
	two.writeCreds(t, fa, "v3")
	eventually(t, "one follows two", func() bool { return one.readCreds(t, fa) == "v3" })
	for _, ws := range []*workspace{one, two} {
		eventually(t, ws.name+" knows the login as its own", func() bool {
			src, _ := source.Resolve(fa, ws.home, ws.state)
			return src == adapter.SourceStore
		})
	}
}

// What a CLI renewed while hauth was stopped is stored at its next start.
func TestRenewedWhileStopped(t *testing.T) {
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	ws := newWorkspace(t, st, "one")
	ws.writeCreds(t, fa, "v1")
	if err := ws.sync.Adopt(context.Background(), fa.Name()); err != nil {
		t.Fatal(err)
	}
	ws.writeCreds(t, fa, "v2")
	ws.run(t)
	eventually(t, "the login is known", func() bool {
		src, _ := source.Resolve(fa, ws.home, ws.state)
		return src == adapter.SourceStore
	})
	if _, rev, _ := st.Get(context.Background(), "alice", fa.Name()); rev != "2" || ws.readCreds(t, fa) != "v2" {
		t.Errorf("rev %s, here %q", rev, ws.readCreds(t, fa))
	}
}

// Stopping stores the last change.
func TestStopStoresTheLastChange(t *testing.T) {
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	ws := newWorkspace(t, st, "one")
	ws.writeCreds(t, fa, "v1")
	if err := ws.sync.Adopt(context.Background(), fa.Name()); err != nil {
		t.Fatal(err)
	}
	stop := ws.runs(t, st)
	ws.writeCreds(t, fa, "v2")
	stop()
	if _, rev, _ := st.Get(context.Background(), "alice", fa.Name()); rev != "2" {
		t.Errorf("rev %s", rev)
	}
}

// The loop brings back no login that was removed here, touches none that is
// not hauth's, and does not lose one because another workspace signed out.
func TestFollowingLeavesOtherLoginsAlone(t *testing.T) {
	ctx := context.Background()
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, gone, own := newWorkspace(t, st, "one"), newWorkspace(t, st, "gone"), newWorkspace(t, st, "own")
	one.writeCreds(t, fa, "v1")
	if err := one.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	own.writeCreds(t, fa, "personal")
	gone.run(t)
	own.run(t)
	eventually(t, "gone has the login", func() bool { return gone.readCreds(t, fa) == "v1" })
	if err := os.Remove(gone.credPath(fa)); err != nil {
		t.Fatal(err)
	}
	one.writeCreds(t, fa, "v2")
	if _, err := one.sync.PushHarness(ctx, fa.Name(), false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := gone.readCreds(t, fa); got != "" {
		t.Errorf("a removed login came back: %q", got)
	}
	if got := own.readCreds(t, fa); got != "personal" {
		t.Errorf("a login of the user was replaced: %q", got)
	}

	// Signed out elsewhere: what is stored holds no login any more.
	one.run(t)
	_, rev, err := st.Get(ctx, "alice", fa.Name())
	if err != nil {
		t.Fatal(err)
	}
	// As hauth 0.2.0 did.
	empty, err := bundle.Build(fa.Name(), "else", nil, fa.IdentityPaths())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(ctx, "alice", fa.Name(), empty, rev); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the login is stored again", func() bool {
		b, _, err := st.Get(ctx, "alice", fa.Name())
		return err == nil && len(b.Manifest.Files) == 1
	})
	if src, _ := source.Resolve(fa, one.home, one.state); src != adapter.SourceStore || one.readCreds(t, fa) != "v2" {
		t.Errorf("source %v, login %q", src, one.readCreds(t, fa))
	}
}

// settledAdapter has settings beside its login, and any number of tokens.
type settledAdapter struct{ *fakeAdapter }

func newSettledAdapter(policy adapter.RefreshPolicy) settledAdapter {
	a := settledAdapter{&fakeAdapter{name: fmt.Sprintf("set%s%d", policy, adapterSeq.Add(1)), policy: policy}}
	adapter.Register(a)
	return a
}

func (a settledAdapter) Paths() []string {
	return []string{a.IdentityPaths()[0], a.settings()}
}
func (a settledAdapter) IdentityPaths() []string { return []string{".config/" + a.name + "/tokens/**"} }
func (a settledAdapter) settings() string        { return ".config/" + a.name + "/settings" }
func (a settledAdapter) token(name string) string {
	return ".config/" + a.name + "/tokens/" + name
}

func (ws *workspace) write(t *testing.T, rel, content string) {
	t.Helper()
	path := filepath.Join(ws.home, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (ws *workspace) read(rel string) string {
	data, _ := os.ReadFile(filepath.Join(ws.home, rel))
	return string(data)
}

func (ws *workspace) push(t *testing.T, name string, want bool) {
	t.Helper()
	if pushed, err := ws.sync.PushHarness(context.Background(), name, false); err != nil || pushed != want {
		t.Errorf("%s: pushed %v, %v", ws.name, pushed, err)
	}
}

// A change of the settings does not carry an old login back into the store.
func TestSettingsDoNotBringBackAnOldLogin(t *testing.T) {
	ctx := context.Background()
	for _, policy := range []adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable} {
		a := newSettledAdapter(policy)
		st := file.New(t.TempDir())
		one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
		one.write(t, a.token("t"), "v1")
		if err := one.sync.Adopt(ctx, a.name); err != nil {
			t.Fatal(err)
		}
		if err := two.sync.RestoreAll(ctx); err != nil {
			t.Fatal(err)
		}
		two.write(t, a.token("t"), "v2")
		two.push(t, a.name, true)

		// The newer login comes here with the same sync.
		one.write(t, a.settings(), "changed")
		one.push(t, a.name, true)
		if got := one.read(a.token("t")); got != "v2" {
			t.Errorf("%s: one has %q", policy, got)
		}
		if err := two.sync.Follow(ctx, a); err != nil || two.read(a.token("t")) != "v2" {
			t.Errorf("%s: two has %q, %v", policy, two.read(a.token("t")), err)
		}
	}
}

// A sign-out in a terminal stays where it happened. A file cut short is none.
func TestNoLoginIsNotStored(t *testing.T) {
	ctx := context.Background()
	a := newSettledAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one := newWorkspace(t, st, "one")
	one.write(t, a.token("t"), "v1")
	one.write(t, a.settings(), "s")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	stored := func(what string) {
		t.Helper()
		if b, rev, err := st.Get(ctx, "alice", a.name); err != nil || rev != "1" || len(b.Manifest.Logins) != 1 {
			t.Errorf("%s: rev %s, %v", what, rev, err)
		}
	}
	for _, cut := range []string{"", " \n"} {
		one.write(t, a.token("t"), cut)
		if err := one.sync.Adopt(ctx, a.name); err == nil {
			t.Error("nothing to adopt, and no error")
		}
		one.push(t, a.name, false)
		stored("a file cut short")
		if got := one.read(a.token("t")); got != "v1" {
			t.Errorf("a file cut short does not come back: %q", got)
		}
	}
}

// A login that goes away while hauth looks on was signed out.
func TestSignedOutByHand(t *testing.T) {
	ctx := context.Background()
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one := newWorkspace(t, st, "one")
	one.writeCreds(t, fa, "v1")
	if err := one.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	remove := func() {
		t.Helper()
		if err := os.Remove(one.credPath(fa)); err != nil {
			t.Fatal(err)
		}
	}
	remove()
	one.push(t, fa.Name(), false)
	if _, rev, err := st.Get(ctx, "alice", fa.Name()); err != nil || rev != "1" {
		t.Errorf("the store follows: rev %s, %v", rev, err)
	}
	one.runs(t, st)()
	if got := one.readCreds(t, fa); got != "" {
		t.Errorf("a start brought back %q", got)
	}
	if err := one.sync.RestoreAll(ctx); err != nil || one.readCreds(t, fa) != "v1" {
		t.Errorf("asked for, the login does not come back: %v", err)
	}
	remove()
	one.run(t)
	eventually(t, "a file lost while hauth was stopped comes back", func() bool { return one.readCreds(t, fa) == "v1" })
}

// A token that replaces another does not leave the old one behind.
func TestReplacedTokenGoesAway(t *testing.T) {
	ctx := context.Background()
	a := newSettledAdapter(adapter.RefreshStable)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.write(t, a.token("old"), "1")
	if err := one.sync.Adopt(ctx, a.name); err != nil {
		t.Fatal(err)
	}
	if err := two.sync.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(one.home, a.token("old"))); err != nil {
		t.Fatal(err)
	}
	one.write(t, a.token("new"), "2")
	one.push(t, a.name, true)
	if err := two.sync.Follow(ctx, a); err != nil {
		t.Fatal(err)
	}
	if two.read(a.token("old")) != "" || two.read(a.token("new")) != "2" {
		t.Errorf("old %q, new %q", two.read(a.token("old")), two.read(a.token("new")))
	}
	if src, _ := source.Resolve(a, two.home, two.state); src != adapter.SourceStore {
		t.Errorf("source %v", src)
	}
}

// What was deleted from the store does not come back from another workspace,
// until someone signs in again.
func TestDeletedStaysDeleted(t *testing.T) {
	ctx := context.Background()
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.writeCreds(t, fa, "v1")
	if err := one.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	if err := two.sync.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := one.sync.DeleteHarness(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	two.writeCreds(t, fa, "v2")
	two.push(t, fa.Name(), false)

	one.writeCreds(t, fa, "again")
	if err := one.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	two.follow(t, fa)
	if got := two.readCreds(t, fa); got != "again" {
		t.Errorf("two has %q", got)
	}
}

// Dotfiles and mounted secrets are links: they are logins like the others.
func TestLinkedLogin(t *testing.T) {
	ctx := context.Background()
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	one, linked := newWorkspace(t, st, "one"), newWorkspace(t, st, "linked")
	one.writeCreds(t, fa, "stored")
	if err := one.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("mounted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(linked.credPath(fa)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, linked.credPath(fa)); err != nil {
		t.Fatal(err)
	}
	if err := linked.sync.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := linked.readCreds(t, fa); got != "mounted" {
		t.Fatalf("the link was replaced: %q", got)
	}
	if src, _ := source.Resolve(fa, linked.home, linked.state); src != adapter.SourceFileExternal {
		t.Errorf("source %v", src)
	}

	// Once in the store, its file is written and the link stays.
	if err := linked.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	one.writeCreds(t, fa, "newer")
	if err := one.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	if err := linked.sync.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(secret); string(got) != "newer" {
		t.Errorf("the file behind the link: %q", got)
	}
	if info, err := os.Lstat(linked.credPath(fa)); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link is gone")
	}
}

// While a sign-in runs, what it writes is not stored before it ends.
func TestPause(t *testing.T) {
	ctx := context.Background()
	fa := newFakeAdapter(adapter.RefreshStable)
	st := file.New(t.TempDir())
	one := newWorkspace(t, st, "one")
	one.writeCreds(t, fa, "v1")
	if err := one.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	stop := one.run(t)
	defer stop()
	rev := func() string {
		_, rev, _ := st.Get(ctx, "alice", fa.Name())
		return rev
	}
	held := make([]*syncer.Held, 2) // a second sign-in takes the place of the first
	for i := range held {
		var err error
		if held[i], err = one.sync.Hold(ctx, fa.Name()); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 15 { // the first ones may come before the watch
		one.writeCreds(t, fa, fmt.Sprint("half", i))
		time.Sleep(20 * time.Millisecond)
	}
	held[0].Release()
	held[0].Release()
	time.Sleep(100 * time.Millisecond)
	if got := rev(); got != "1" {
		t.Errorf("stored during a sign-in: rev %s", got)
	}
	held[1].Release()
	eventually(t, "it is stored", func() bool { return rev() == "2" })
}

// A CLI that renews its login empties the file before it writes it. The loop
// must not take that moment for a lost login, and put the old one back.
func TestRenewedUnderTheEyesOfTheLoop(t *testing.T) {
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	ws := newWorkspace(t, st, "one")
	// Long enough for a slow machine to finish writing meanwhile.
	const debounce = 150 * time.Millisecond
	ws.sync = syncer.New(syncer.Config{Store: st, User: "alice", Instance: ws.name, Home: ws.home, StateDir: ws.state,
		Debounce: debounce, Poll: 20 * time.Millisecond})
	ws.writeCreds(t, fa, "v0")
	if err := ws.sync.Adopt(context.Background(), fa.Name()); err != nil {
		t.Fatal(err)
	}
	ws.run(t)
	for i := range 20 {
		// This wakes the loop when the file is empty.
		if err := os.Chmod(ws.credPath(fa), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(debounce + time.Duration(i%10-2)*100*time.Microsecond)
		f, err := os.OpenFile(ws.credPath(fa), os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			// A file being emptied can still show the date it had before.
			before := time.Now().Add(-time.Minute)
			if err := os.Chtimes(ws.credPath(fa), before, before); err != nil {
				t.Fatal(err)
			}
			time.Sleep(debounce / 3)
		}
		time.Sleep(300 * time.Microsecond)
		want := fmt.Sprintf("v%d", i+1)
		if _, err := f.WriteString(want); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		eventually(t, want+" is kept and stored", func() bool {
			b, _, err := st.Get(context.Background(), "alice", fa.Name())
			if err != nil {
				return false
			}
			files, err := bundle.Open(b)
			return err == nil && string(files[fa.Paths()[0]]) == want && ws.readCreds(t, fa) == want
		})
	}
}

// What a sign-in starts from is not a file that a CLI is about to write.
func TestRenewedAsASignInStarts(t *testing.T) {
	ctx := context.Background()
	fa := newFakeAdapter(adapter.RefreshRotating)
	st := file.New(t.TempDir())
	ws := newWorkspace(t, st, "one")
	const debounce = 150 * time.Millisecond
	ws.sync = syncer.New(syncer.Config{Store: st, User: "alice", Instance: ws.name, Home: ws.home, StateDir: ws.state, Debounce: debounce})
	ws.writeCreds(t, fa, "v1")
	if err := ws.sync.Adopt(ctx, fa.Name()); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(ws.credPath(fa), 0); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	time.AfterFunc(debounce/3, func() { wrote <- os.WriteFile(ws.credPath(fa), []byte("v2"), 0o600) })
	held, err := ws.sync.Hold(ctx, fa.Name())
	if err != nil {
		t.Fatal(err)
	}
	held.Release()
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	b, _, err := st.Get(ctx, "alice", fa.Name())
	if err != nil {
		t.Fatal(err)
	}
	files, err := bundle.Open(b)
	if got := string(files[fa.Paths()[0]]); err != nil || got != "v2" || ws.readCreds(t, fa) != "v2" {
		t.Errorf("stored %q, here %q, %v", got, ws.readCreds(t, fa), err)
	}
}

// Someone who signed out with the CLI itself does not slow down each look.
func TestSignedOutByHandIsNotLookedAtTwice(t *testing.T) {
	ctx := context.Background()
	const debounce = 2 * time.Second
	for _, out := range []string{"of one", "of all"} {
		a := newServersAdapter(adapter.RefreshRotating)
		st := file.New(t.TempDir())
		ws := newWorkspace(t, st, "one")
		ws.sync = syncer.New(syncer.Config{Store: st, User: "alice", Instance: ws.name, Home: ws.home, StateDir: ws.state, Debounce: debounce})
		ws.put(t, a, "a=1 b=1")
		if err := ws.sync.Adopt(ctx, a.Name()); err != nil {
			t.Fatal(err)
		}
		path := ws.credPath(a.fakeAdapter)
		if out == "of all" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		} else {
			ws.put(t, a, "a=1")
			before := time.Now().Add(-time.Minute)
			if err := os.Chtimes(path, before, before); err != nil {
				t.Fatal(err)
			}
		}
		began := time.Now()
		for range 3 {
			if err := ws.sync.Follow(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		if took := time.Since(began); took >= debounce {
			t.Errorf("signed out %s: three looks took %s", out, took)
		}
	}
}
