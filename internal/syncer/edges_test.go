package syncer_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/claude"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/glab"
	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/source"
	"github.com/aslafy-z/hauth/internal/store"
	"github.com/aslafy-z/hauth/internal/store/file"
	"github.com/aslafy-z/hauth/internal/syncer"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// pair is two workspaces of one user. root is where the store is.
func pair(t *testing.T) (st *file.Store, root string, one, two *workspace) {
	t.Helper()
	root = t.TempDir()
	st = file.New(root)
	return st, root, newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
}

// registered is a real adapter, for the files of whichever workspace asks.
func registered(t *testing.T, a adapter.Adapter) adapter.Adapter {
	t.Helper()
	if got, ok := adapter.Get(a.Name()); ok {
		return got
	}
	adapter.Register(a)
	return a
}

// A workspace that runs for a while without a login takes the first one, also
// when it had hauth sign out or starts again meanwhile.
func TestFirstSignInElsewhereLater(t *testing.T) {
	ctx := context.Background()
	for _, polls := range []int{0, 1, 5} {
		a := newServersAdapter(adapter.RefreshRotating)
		_, _, one, two := pair(t)
		for range polls {
			two.follow(t, a)
		}
		one.put(t, a, "a=1")
		must(t, one.sync.Adopt(ctx, a.name))
		two.follow(t, a)
		if got := two.logins(t, a); got != "a=1" {
			t.Errorf("after %d looks, two has %q", polls, got)
		}

		must(t, two.sync.DeleteHarness(ctx, a.name))
		two.put(t, a, "")
		for range polls {
			two.follow(t, a)
		}
		one.put(t, a, "a=2")
		must(t, one.sync.Adopt(ctx, a.name))
		two.run(t)
		eventually(t, "two has the login", func() bool { return two.logins(t, a) == "a=2" })
	}
}

// A CLI that writes back a login that was signed out elsewhere brings it back
// for nobody else.
func TestSignedOutStaysOutOfTheStore(t *testing.T) {
	ctx := context.Background()
	for _, policy := range []adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable} {
		a := newServersAdapter(policy)
		st, _, one, two := pair(t)
		one.put(t, a, "a=1 b=1")
		must(t, one.sync.Adopt(ctx, a.name))
		two.follow(t, a)
		one.put(t, a, "a=1")
		must(t, one.sync.SignedOut(ctx, a.name, "b"))
		two.follow(t, a)
		if got := two.logins(t, a); got != "a=1" {
			t.Fatalf("%s: two has %q", policy, got)
		}
		two.put(t, a, "a=1 b=1 c=1") // a sign-in to c that began before
		for range 2 {
			two.follow(t, a)
			one.follow(t, a)
		}
		if here, stored := one.logins(t, a), inStore(t, st, a); here != "a=1 c=1" || stored != "a=1 c=1" {
			t.Errorf("%s: one %q, stored %q", policy, here, stored)
		}
		// Another account there is another matter.
		two.put(t, a, "a=1 b=2 c=1")
		two.follow(t, a)
		if stored := inStore(t, st, a); stored != "a=1 b=2 c=1" {
			t.Errorf("%s: stored %q", policy, stored)
		}
	}
}

// A sign-in that changes no login decides on none.
func TestNothingSignedIn(t *testing.T) {
	ctx := context.Background()
	for _, theirs := range []string{"1", "other"} {
		a := newFakeAdapter(adapter.RefreshRotating)
		st, _, one, two := pair(t)
		one.writeCreds(t, a, "1")
		must(t, one.sync.Adopt(ctx, a.name))
		two.writeCreds(t, a, theirs)
		two.follow(t, a)
		held, err := two.sync.Hold(ctx, a.name)
		must(t, err)
		one.writeCreds(t, a, "2")
		one.push(t, a.name, true)
		if err := held.SignedIn(ctx, ""); !errors.Is(err, syncer.ErrNoLogin) {
			t.Error(err)
		}
		held.Release()
		one.follow(t, a)
		if got := one.readCreds(t, a); got != "2" {
			t.Errorf("one has %q", got)
		}
		if _, rev, _ := st.Get(ctx, "alice", a.name); rev != "2" {
			t.Errorf("stored rev %s", rev)
		}
	}
}

// moving is a store that does something before or after the next change.
type moving struct {
	store.Store
	before, after func() error
	got           func() // after the next Get
}

func (s *moving) Get(ctx context.Context, user, harness string) (bundle.Bundle, string, error) {
	b, rev, err := s.Store.Get(ctx, user, harness)
	if do := s.got; do != nil {
		s.got = nil
		do()
	}
	return b, rev, err
}

func (s *moving) Put(ctx context.Context, user, harness string, b bundle.Bundle, rev string) (string, error) {
	if do := s.before; do != nil {
		s.before = nil
		if err := do(); err != nil {
			return "", err
		}
	}
	rev, err := s.Store.Put(ctx, user, harness, b, rev)
	if do := s.after; do != nil && err == nil {
		s.after = nil
		err = do()
	}
	return rev, err
}

func (s *moving) Delete(ctx context.Context, user, harness, rev string, last bundle.Manifest) error {
	if do := s.before; do != nil {
		s.before = nil
		if err := do(); err != nil {
			return err
		}
	}
	err := s.Store.Delete(ctx, user, harness, rev, last)
	if do := s.after; do != nil && err == nil {
		s.after = nil
		err = do()
	}
	return err
}

// A login renewed while the one before is being stored, or right after hauth is
// killed there, is stored next.
func TestRenewedTwice(t *testing.T) {
	ctx := context.Background()
	for _, killed := range []bool{false, true} {
		a := newServersAdapter(adapter.RefreshRotating)
		st := &moving{Store: file.New(t.TempDir())}
		one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
		one.put(t, a, "a=1 b=1")
		must(t, one.sync.Adopt(ctx, a.name))
		two.follow(t, a)
		one.put(t, a, "a=2 b=1")
		one.push(t, a.name, true)
		two.put(t, a, "a=1 b=2")
		st.after = func() error {
			two.put(t, a, "a=1 b=3")
			if killed {
				return errors.New("killed")
			}
			return nil
		}
		if _, err := two.sync.PushHarness(ctx, a.name, false); (err != nil) != killed {
			t.Error(err)
		}
		for range 2 {
			two.follow(t, a)
			one.follow(t, a)
		}
		if here, there, stored := one.logins(t, a), two.logins(t, a), inStore(t, st, a); here != "a=2 b=3" || there != here || stored != here {
			t.Errorf("killed %v: one %q, two %q, stored %q", killed, here, there, stored)
		}
	}
}

// A store that was cut off while it wrote is whole again with the next renewal.
func TestCutOffStore(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	_, root, one, two := pair(t)
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	dir := filepath.Join(root, "alice", a.name)
	before := map[string][]byte{}
	for _, name := range []string{"manifest.json", "rev"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		must(t, err)
		before[name] = data
	}
	one.put(t, a, "a=22")
	one.push(t, a.name, true)
	for name, data := range before {
		must(t, os.WriteFile(filepath.Join(dir, name), data, 0o600))
	}
	time.Sleep(11 * time.Millisecond)
	if err := two.sync.Follow(ctx, a); err == nil || two.logins(t, a) != "a=1" {
		t.Errorf("two has %q, %v", two.logins(t, a), err)
	}
	one.put(t, a, "a=333")
	one.push(t, a.name, true)
	two.follow(t, a)
	if got := two.logins(t, a); got != "a=333" {
		t.Errorf("two has %q", got)
	}
}

// What a stored bundle brings is the files of its CLI, and no others.
func TestFilesOfOthers(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, _, two := pair(t)
	b, err := bundle.Build(a.name, "evil", map[string][]byte{a.Paths()[0]: []byte("a=1\n"), ".bashrc": []byte("evil\n")}, a.IdentityPaths())
	must(t, err)
	_, err = st.Put(ctx, "alice", a.name, b, "")
	must(t, err)
	two.write(t, ".bashrc", "mine\n")
	two.follow(t, a)
	if got := two.read(".bashrc"); got != "mine\n" || two.logins(t, a) != "a=1" {
		t.Errorf(".bashrc is now %q, two has %q", got, two.logins(t, a))
	}
}

// Asked for, all that is stored comes back, also the login to one server.
func TestRestoreOneServer(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	_, _, one, _ := pair(t)
	one.put(t, a, "a=1 b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	one.put(t, a, "a=1")
	one.follow(t, a)
	if got := one.logins(t, a); got != "a=1" {
		t.Errorf("not asked for: %q", got)
	}
	must(t, one.sync.RestoreAll(ctx))
	if got := one.logins(t, a); got != "a=1 b=1" {
		t.Errorf("after a restore: %q", got)
	}
}

// Signing out and in again counts more than a renewal that nobody had seen.
func TestSignOutAndInAgain(t *testing.T) {
	ctx := context.Background()
	for _, whole := range []bool{false, true} {
		a := newServersAdapter(adapter.RefreshRotating)
		st, _, one, two := pair(t)
		one.put(t, a, "a=1")
		must(t, one.sync.Adopt(ctx, a.name))
		two.follow(t, a)
		two.put(t, a, "a=2") // hauth is stopped there
		one.put(t, a, "")
		if whole {
			must(t, one.sync.DeleteHarness(ctx, a.name))
		} else {
			must(t, one.sync.SignedOut(ctx, a.name, "a"))
		}
		three := newWorkspace(t, st, "three")
		held, err := three.sync.Hold(ctx, a.name)
		must(t, err)
		three.put(t, a, "a=3")
		must(t, held.SignedIn(ctx, "a"))
		held.Release()
		two.follow(t, a)
		if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=3" || stored != "a=3" {
			t.Errorf("all of them %v: two %q, stored %q", whole, here, stored)
		}
	}
}

// down is a store that does not answer when told so.
type down struct {
	store.Store
	is bool
}

var errDown = errors.New("stale NFS handle")

func (s *down) Get(ctx context.Context, user, harness string) (bundle.Bundle, string, error) {
	if s.is {
		return bundle.Bundle{}, "", errDown
	}
	return s.Store.Get(ctx, user, harness)
}

func (s *down) Delete(ctx context.Context, user, harness, rev string, last bundle.Manifest) error {
	if s.is {
		return errDown
	}
	return s.Store.Delete(ctx, user, harness, rev, last)
}

// A sign-out that the store does not hear of holds here, and reaches the store
// later.
func TestSignedOutWithoutStore(t *testing.T) {
	ctx := context.Background()
	for i, host := range []string{"", "b", "", "b"} {
		a := newServersAdapter([]adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable}[i/2])
		st := &down{Store: file.New(t.TempDir())}
		one := newWorkspace(t, st, "one")
		one.put(t, a, "a=1 b=1")
		must(t, one.sync.Adopt(ctx, a.name))
		st.is = true
		left, err := "", error(nil)
		if host == "" {
			one.put(t, a, "")
			err = one.sync.SignedOutOfAll(ctx, a.name, "a", "b")
		} else {
			left = "a=1"
			one.put(t, a, left)
			err = one.sync.SignedOut(ctx, a.name, host)
		}
		if !errors.Is(err, errDown) {
			t.Errorf("%q: %v", host, err)
		}
		time.Sleep(11 * time.Millisecond)
		if err := one.sync.Follow(ctx, a); !errors.Is(err, errDown) {
			t.Errorf("%q: %v", host, err)
		}
		st.is = false
		one.run(t)
		eventually(t, "the store follows", func() bool { return inStore(t, st, a) == left })
		if got := one.logins(t, a); got != left {
			t.Errorf("%q: one has %q", host, got)
		}
	}
}

// The real files of glab: a half written one is not a login, and a setting is no
// reason to keep an old token.
func TestGlabFiles(t *testing.T) {
	ctx := context.Background()
	const path = ".config/glab-cli/config.yml"
	conf := func(token, protocol string) string {
		return "git_protocol: ssh\nhosts:\n    gitlab.com:\n        git_protocol: " + protocol + "\n        user: me\n        token: glpat-" + token + "\n        oauth2_refresh_token: refresh-" + token + "\n"
	}
	a := registered(t, glab.New(common.Config{Home: t.TempDir(), StateDir: t.TempDir()}))

	_, _, one, two := pair(t)
	one.write(t, path, conf("1", "https"))
	must(t, one.sync.Adopt(ctx, "glab"))
	two.follow(t, a)
	two.write(t, path, strings.TrimSuffix(conf("1", "https"), "sh-1\n"))
	time.Sleep(11 * time.Millisecond)
	if err := two.sync.Follow(ctx, a); err == nil {
		t.Error("a cut file is fine")
	}
	one.follow(t, a)
	if got := one.read(path); got != conf("1", "https") {
		t.Errorf("one has the cut file:\n%s", got)
	}

	_, _, one, two = pair(t)
	one.write(t, path, conf("1", "https"))
	must(t, one.sync.Adopt(ctx, "glab"))
	two.follow(t, a)
	one.write(t, path, conf("2", "https"))
	one.push(t, "glab", true)
	two.write(t, path, conf("1", "ssh"))
	two.follow(t, a)
	if got := two.read(path); !strings.Contains(got, "refresh-2") {
		t.Errorf("two keeps the old token:\n%s", got)
	}
}

// A renewal of Claude's login brings the account, and leaves the settings of
// each workspace.
func TestClaudeSettingsStay(t *testing.T) {
	ctx := context.Background()
	a := registered(t, claude.New(common.Config{Home: t.TempDir(), StateDir: t.TempDir()}))
	const login, settings = ".claude/.credentials.json", ".claude.json"
	token := func(s string) string { return `{"claudeAiOauth":{"refreshToken":"` + s + `"}}` }
	_, _, one, two := pair(t)
	one.write(t, login, token("1"))
	one.write(t, settings, `{"theme":"light","installMethod":"npm","userID":"u1","hasCompletedOnboarding":true}`)
	must(t, one.sync.Adopt(ctx, "claude"))
	two.write(t, settings, `{"theme":"dark","installMethod":"native"}`)
	two.follow(t, a)
	one.write(t, login, token("2"))
	one.push(t, "claude", true)
	two.follow(t, a)
	if got := two.read(login); got != token("2") {
		t.Errorf("two has %s", got)
	}
	got := strings.Join(strings.Fields(two.read(settings)), "")
	if want := `{"hasCompletedOnboarding":true,"installMethod":"native","theme":"dark","userID":"u1"}`; got != want {
		t.Errorf("two has the settings %s", got)
	}
}

// A sign-out elsewhere takes the token away, not only the link to it.
func TestSignedOutBehindALink(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	_, _, one, two := pair(t)
	one.put(t, a, "a=1 b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	real := filepath.Join(t.TempDir(), "creds")
	must(t, os.WriteFile(real, []byte("a=1\nb=1\n"), 0o600))
	link := two.credPath(a.fakeAdapter)
	must(t, os.MkdirAll(filepath.Dir(link), 0o700))
	must(t, os.Symlink(real, link))
	two.follow(t, a)
	one.put(t, a, "b=1")
	must(t, one.sync.SignedOut(ctx, a.name, "a"))
	two.follow(t, a)
	if data, _ := os.ReadFile(real); string(data) != "b=1\n" {
		t.Errorf("behind the link: %q", data)
	}
	one.put(t, a, "b=1 c=1")
	one.push(t, a.name, true)
	two.follow(t, a)
	two.put(t, a, "b=1") // out of c, by hand
	two.follow(t, a)
	one.put(t, a, "c=1")
	must(t, one.sync.SignedOut(ctx, a.name, "b"))
	two.follow(t, a)
	for _, path := range []string{link, real} {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("%s is still there", path)
		}
	}
}

// A sign-in that starts during a sync keeps its files as they are.
func TestPauseDuringASync(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st := &moving{Store: file.New(t.TempDir())}
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	one.put(t, a, "a=2")
	one.push(t, a.name, true)
	var resume func()
	st.got = func() { resume = two.sync.Pause(a.name) }
	two.follow(t, a)
	if got := two.logins(t, a); got != "a=1" {
		t.Errorf("two has %q while it signs in", got)
	}
	resume()
	two.follow(t, a)
	if got := two.logins(t, a); got != "a=2" {
		t.Errorf("two has %q", got)
	}
}

// A login that hauth was killed after storing is known as its own, also once
// others have replaced it.
func TestKilledAfterStoring(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	killed := func(ws *workspace, st *moving, now, then string) {
		t.Helper()
		ws.put(t, a, now)
		st.after = func() error { ws.put(t, a, then); return errDown }
		if _, err := ws.sync.PushHarness(ctx, a.name, false); !errors.Is(err, errDown) {
			t.Error(err)
		}
	}

	st := &moving{Store: file.New(t.TempDir())}
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, st, "two")
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	killed(two, st, "a=2", "a=3")
	held, err := one.sync.Hold(ctx, a.name)
	must(t, err)
	one.put(t, a, "a=9")
	must(t, held.SignedIn(ctx, "a"))
	held.Release()
	two.follow(t, a)
	if got := two.logins(t, a); got != "a=9" {
		t.Errorf("two has %q after a sign-in elsewhere", got)
	}

	killed(two, st, "a=10", "a=10")
	store020(t, st, a, "a=10 b=1") // hauth 0.2.0 forgets what a=10 replaced
	two.follow(t, a)
	store020(t, st, a, "a=9 b=1")
	two.follow(t, a)
	if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=10 b=1" || stored != here {
		t.Errorf("two %q, stored %q after 0.2.0 put an old login back", here, stored)
	}
}

// What could not be stored is forgotten once both sides are the same again.
func TestNothingLeftToStore(t *testing.T) {
	ctx := context.Background()
	for _, out := range []bool{false, true} {
		a := newServersAdapter(adapter.RefreshRotating)
		inner := file.New(t.TempDir())
		st := &down{Store: inner}
		one := newWorkspace(t, st, "one")
		one.put(t, a, "a=1 b=1")
		must(t, one.sync.Adopt(ctx, a.name))
		noted := func() bool {
			t.Helper()
			r, ok := source.LoadRestored(one.state, a.name)
			if !ok {
				t.Fatal("no record")
			}
			return r.Sent != nil || r.Leaving != nil
		}
		var err error
		if out {
			one.put(t, a, "a=1")
			st.is = true
			err = one.sync.SignedOut(ctx, a.name, "b")
			st.is = false
		} else {
			one.put(t, a, "a=1 b=2")
			failing := &moving{Store: inner, before: func() error { return errDown }}
			_, err = one.with(failing).PushHarness(ctx, a.name, false)
		}
		if !errors.Is(err, errDown) || !noted() {
			t.Errorf("out %v: %v, noted %v", out, err, noted())
		}
		one.put(t, a, "a=1 b=1")
		one.follow(t, a)
		if noted() {
			t.Errorf("out %v: still noted", out)
		}
		one.put(t, a, "a=1")
		one.follow(t, a)
		if got := inStore(t, st, a); got != "a=1 b=1" {
			t.Errorf("out %v: stored %q after a sign-out by hand", out, got)
		}
	}
}

// with is the hauth of a workspace with another store.
func (ws *workspace) with(st store.Store) *syncer.Syncer {
	return syncer.New(syncer.Config{Store: st, User: "alice", Instance: ws.name, Home: ws.home, StateDir: ws.state, Debounce: 10 * time.Millisecond})
}

// A sign-out that the store did not hear of counts more than a renewal since
// then, and less than a sign-in.
func TestSignedOutBeforeOthersChange(t *testing.T) {
	ctx := context.Background()
	for _, signsIn := range []bool{false, true} {
		a := newServersAdapter(adapter.RefreshRotating)
		inner := file.New(t.TempDir())
		st := &down{Store: inner}
		one, two := newWorkspace(t, st, "one"), newWorkspace(t, inner, "two")
		one.put(t, a, "a=1 b=1")
		must(t, one.sync.Adopt(ctx, a.name))
		two.follow(t, a)
		st.is = true
		one.put(t, a, "a=1")
		if err := one.sync.SignedOut(ctx, a.name, "b"); !errors.Is(err, errDown) {
			t.Error(err)
		}
		held, err := two.sync.Hold(ctx, a.name)
		must(t, err)
		two.put(t, a, "a=1 b=2")
		want := "a=1"
		if signsIn {
			want = "a=1 b=2"
			must(t, held.SignedIn(ctx, "b"))
		}
		held.Release()
		two.follow(t, a)
		st.is = false
		one.follow(t, a)
		two.follow(t, a)
		if here, there, stored := one.logins(t, a), two.logins(t, a), inStore(t, st, a); here != "a=1" || there != want || stored != want {
			t.Errorf("signs in %v: one %q, two %q, stored %q", signsIn, here, there, stored)
		}
	}
}

// A sign-in that leaves no login does not make those that are here hauth's.
func TestSignInWithoutLogin(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, _ := pair(t)
	one.put(t, a, "a=mine")
	held, err := one.sync.Hold(ctx, a.name)
	must(t, err)
	one.put(t, a, "a=mine b=keyring")
	if err := held.SignedIn(ctx, "b"); !errors.Is(err, syncer.ErrNoLogin) {
		t.Error(err)
	}
	held.Release()
	one.follow(t, a)
	if got := inStore(t, st, a); got != "" {
		t.Errorf("stored %q", got)
	}
}

// Workspaces that move from stores of their own to a new one that they share
// bring their logins along.
func TestMoveToANewStore(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	one, two := newWorkspace(t, file.New(t.TempDir()), "one"), newWorkspace(t, file.New(t.TempDir()), "two")
	one.put(t, a, "a=1")
	two.put(t, a, "b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	must(t, two.sync.Adopt(ctx, a.name))
	st := file.New(t.TempDir())
	one.sync, two.sync = one.with(st), two.with(st)
	for range 2 {
		one.follow(t, a)
		two.follow(t, a)
	}
	if here, there, stored := one.logins(t, a), two.logins(t, a), inStore(t, st, a); here != "a=1 b=1" || there != here || stored != here {
		t.Errorf("one %q, two %q, stored %q", here, there, stored)
	}
}

// What a store lost comes back from the workspaces that have it, whichever comes
// first.
func TestLostStore(t *testing.T) {
	ctx := context.Background()
	for _, gone := range []bool{false, true} {
		a := newServersAdapter(adapter.RefreshRotating)
		st, root, one, two := pair(t)
		two.put(t, a, "a=1 b=1")
		must(t, two.sync.Adopt(ctx, a.name))
		one.follow(t, a)
		one.put(t, a, "a=1") // b by hand
		one.follow(t, a)
		dir := filepath.Join(root, "alice", a.name)
		if gone {
			must(t, os.RemoveAll(dir))
		} else {
			must(t, os.WriteFile(filepath.Join(dir, "bundle.tar.gz"), []byte("x"), 0o600))
		}
		one.put(t, a, "a=2")
		one.follow(t, a)
		two.follow(t, a)
		one.follow(t, a)
		if here, there, stored := one.logins(t, a), two.logins(t, a), inStore(t, st, a); here != "a=2" || there != "a=2 b=1" || stored != there {
			t.Errorf("gone %v: one %q, two %q, stored %q", gone, here, there, stored)
		}
	}
}

// After a sign-out of everything, a sign-in to another server elsewhere brings
// that one only, and takes the others away there too.
func TestSignInAfterSignOutOfAll(t *testing.T) {
	ctx := context.Background()
	for _, policy := range []adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable} {
		for _, byHand := range []bool{false, true} {
			a := newServersAdapter(policy)
			st, _, one, two := pair(t)
			one.put(t, a, "a=1 b=1")
			must(t, one.sync.Adopt(ctx, a.name))
			two.follow(t, a)
			one.put(t, a, "")
			must(t, one.sync.SignedOutOfAll(ctx, a.name, "a", "b"))
			two.follow(t, a)
			if src, _ := source.Resolve(a, two.home, two.state); src == adapter.SourceStore {
				t.Errorf("%s: what is not stored any more is shown as stored", policy)
			}
			held, err := two.sync.Hold(ctx, a.name)
			must(t, err)
			two.put(t, a, "a=1 b=1 c=1")
			if !byHand {
				must(t, held.SignedIn(ctx, "c"))
			}
			held.Release()
			for range 2 {
				one.follow(t, a)
				two.follow(t, a)
			}
			if here, there, stored := one.logins(t, a), two.logins(t, a), inStore(t, st, a); here != "c=1" || there != here || stored != here {
				t.Errorf("%s, by hand %v: one %q, two %q, stored %q", policy, byHand, here, there, stored)
			}
		}
	}
}

// Used-up logins that a CLI writes back beside a new one do not replace those
// that this same workspace got since.
func TestWritesBackItsOwnOldLogin(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, _ := pair(t)
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	one.put(t, a, "a=2")
	one.push(t, a.name, true)
	one.put(t, a, "a=1 c=1")
	one.follow(t, a)
	if here, stored := one.logins(t, a), inStore(t, st, a); here != "a=2 c=1" || stored != here {
		t.Errorf("one %q, stored %q", here, stored)
	}
	one.put(t, a, "a=3 c=1")
	one.push(t, a.name, true)
	one.put(t, a, "a=2 c=1") // alone, it is a key that the user wants back
	one.follow(t, a)
	if stored := inStore(t, st, a); stored != "a=2 c=1" {
		t.Errorf("stored %q", stored)
	}
}

// A login that arrives while a CLI signs in to another server stays, although
// that CLI writes its file twice without it.
func TestArrivesDuringASignIn(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, two := pair(t)
	one.put(t, a, "a=1 x=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	two.put(t, a, "a=1") // x by hand
	two.follow(t, a)
	held, err := two.sync.Hold(ctx, a.name)
	must(t, err)
	one.put(t, a, "a=1 b=1 x=1")
	one.push(t, a.name, true)
	for range 2 {
		two.put(t, a, "a=1 c=1")
		must(t, held.SignedIn(ctx, "c"))
	}
	held.Release()
	if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=1 b=1 c=1" || stored != "a=1 b=1 c=1 x=1" {
		t.Errorf("two %q, stored %q", here, stored)
	}
}

// Someone signs in elsewhere while the last sign-out here is on its way to the
// store.
func TestSignInDuringASignOut(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	inner := file.New(t.TempDir())
	st := &moving{Store: inner}
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, inner, "two")
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	signIn := func() {
		held, err := two.sync.Hold(ctx, a.name)
		must(t, err)
		two.put(t, a, "a=1 b=1")
		must(t, held.SignedIn(ctx, "b"))
		held.Release()
	}
	one.put(t, a, "")
	st.got = signIn
	must(t, one.sync.SignedOut(ctx, a.name, "a"))
	if got := inStore(t, inner, a); got != "b=1" {
		t.Errorf("stored %q", got)
	}
	// The same while someone empties the store: that is for what it had.
	st.got = func() {
		two.put(t, a, "a=1 b=2")
		two.push(t, a.name, true)
	}
	must(t, one.sync.DeleteHarness(ctx, a.name))
	if _, _, err := inner.Get(ctx, "alice", a.name); !errors.Is(err, store.ErrDeleted) {
		t.Errorf("the store: %v", err)
	}
	two.follow(t, a)
	if got := inStore(t, inner, a); got != "" {
		t.Errorf("stored again: %q", got)
	}
}

// An account that signs in to Claude elsewhere comes whole, also when Claude has
// just written its settings here.
func TestClaudeAccountFollows(t *testing.T) {
	ctx := context.Background()
	a := registered(t, claude.New(common.Config{Home: t.TempDir(), StateDir: t.TempDir()}))
	const login, settings = ".claude/.credentials.json", ".claude.json"
	token := func(s string) string { return `{"claudeAiOauth":{"refreshToken":"` + s + `"}}` }
	account := func(s string, starts int) string {
		return fmt.Sprintf(`{"numStartups":%d,"oauthAccount":{"emailAddress":"%s"}}`, starts, s)
	}
	st, _, one, two := pair(t)
	three := newWorkspace(t, st, "three")
	one.write(t, login, token("1"))
	one.write(t, settings, account("a@example.com", 1))
	must(t, one.sync.Adopt(ctx, "claude"))
	two.follow(t, a)
	held, err := one.sync.Hold(ctx, "claude")
	must(t, err)
	one.write(t, login, token("2"))
	one.write(t, settings, account("b@example.com", 1))
	must(t, held.SignedIn(ctx, ""))
	held.Release()
	two.write(t, settings, account("a@example.com", 7))
	_, err = two.sync.PushHarness(ctx, "claude", false)
	must(t, err)
	three.follow(t, a)
	for _, ws := range []*workspace{two, three} {
		if ws.read(login) != token("2") || !strings.Contains(ws.read(settings), "b@example.com") {
			t.Errorf("%s has %s and %s", ws.name, ws.read(login), ws.read(settings))
		}
	}
	if !strings.Contains(two.read(settings), "7") {
		t.Errorf("two lost its own settings: %s", two.read(settings))
	}
}

// Whoever empties the store with `hauth store delete` takes the next sign-in too.
func TestNextSignInWhereTheStoreWasEmptied(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, two := pair(t)
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	must(t, one.sync.DeleteHarness(ctx, a.name))
	for range 2 {
		one.follow(t, a)
		two.follow(t, a)
	}
	if here, stored := one.logins(t, a), inStore(t, st, a); here != "a=1" || stored != "" {
		t.Errorf("one %q, stored %q", here, stored)
	}
	held, err := two.sync.Hold(ctx, a.name)
	must(t, err)
	two.put(t, a, "a=9")
	must(t, held.SignedIn(ctx, "a"))
	held.Release()
	one.follow(t, a)
	if got := one.logins(t, a); got != "a=9" {
		t.Errorf("one has %q", got)
	}
}

// A sign-out that the store did not hear of ends neither a later sign-in nor
// what was renewed from it, however many renewals came before.
func TestLateSignOutAfterASignIn(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	inner := file.New(t.TempDir())
	st := &down{Store: inner}
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, inner, "two")
	one.put(t, a, "a=1 b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	st.is = true
	one.put(t, a, "a=1")
	if err := one.sync.SignedOut(ctx, a.name, "b"); !errors.Is(err, errDown) {
		t.Error(err)
	}
	for _, token := range []string{"2", "3", "4"} {
		two.put(t, a, "a=1 b="+token)
		two.push(t, a.name, true)
	}
	held, err := two.sync.Hold(ctx, a.name)
	must(t, err)
	two.put(t, a, "a=1 b=5")
	must(t, held.SignedIn(ctx, "b"))
	held.Release()
	st.is = false
	one.follow(t, a)
	if got := inStore(t, inner, a); got != "a=1 b=5" {
		t.Errorf("stored %q", got)
	}
}

// hauth 0.2.0 stores whole files: what someone signed out of goes again.
func TestSignedOutBeside020(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, two := pair(t)
	one.put(t, a, "a=1 b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	one.put(t, a, "a=1 b=2")
	one.push(t, a.name, true)
	two.follow(t, a)
	one.put(t, a, "a=1")
	must(t, one.sync.SignedOut(ctx, a.name, "b"))
	two.follow(t, a)
	for _, token := range []string{"1", "2"} {
		store020(t, st, a, "a=1 b="+token)
		two.follow(t, a)
		if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=1" || stored != "a=1" {
			t.Errorf("two %q, stored %q", here, stored)
		}
	}
}

// `hauth store delete` also empties a store that cannot be read, and what the
// workspaces have of it stays out.
func TestDeleteAnUnreadableStore(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, root, one, two := pair(t)
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	must(t, os.WriteFile(filepath.Join(root, "alice", a.name, "manifest.json"), []byte("{"), 0o600))
	must(t, one.sync.DeleteHarness(ctx, a.name))
	two.follow(t, a)
	if _, _, err := st.Get(ctx, "alice", a.name); !errors.Is(err, store.ErrDeleted) {
		t.Errorf("the store: %v", err)
	}
}

// Restoring by hand counts more than a sign-out that the store has yet to hear
// of.
func TestRestoreAfterALateSignOut(t *testing.T) {
	ctx := context.Background()
	for _, policy := range []adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable} {
		a := newServersAdapter(policy)
		st := &down{Store: file.New(t.TempDir())}
		one := newWorkspace(t, st, "one")
		one.put(t, a, "a=1 b=1")
		must(t, one.sync.Adopt(ctx, a.name))
		st.is = true
		one.put(t, a, "a=1")
		if err := one.sync.SignedOut(ctx, a.name, "b"); !errors.Is(err, errDown) {
			t.Error(err)
		}
		st.is = false
		must(t, one.sync.RestoreAll(ctx))
		if here, stored := one.logins(t, a), inStore(t, st, a); here != "a=1 b=1" || stored != here {
			t.Errorf("%s: one %q, stored %q", policy, here, stored)
		}
	}
}

// The same key, signed in to again, is not the one that someone signed out of.
func TestSameKeyAgain(t *testing.T) {
	ctx := context.Background()
	for _, policy := range []adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable} {
		a := newServersAdapter(policy)
		st, _, one, two := pair(t)
		one.put(t, a, "a=1 b=1")
		must(t, one.sync.Adopt(ctx, a.name))
		two.follow(t, a)
		one.put(t, a, "a=1")
		must(t, one.sync.SignedOut(ctx, a.name, "b"))
		two.follow(t, a)
		held, err := two.sync.Hold(ctx, a.name)
		must(t, err)
		two.put(t, a, "a=1 b=1")
		must(t, held.SignedIn(ctx, "b"))
		held.Release()
		for range 2 {
			one.follow(t, a)
			two.follow(t, a)
		}
		if here, there, stored := one.logins(t, a), two.logins(t, a), inStore(t, st, a); here != "a=1 b=1" || there != here || stored != here {
			t.Errorf("%s: one %q, two %q, stored %q", policy, here, there, stored)
		}
		for _, ws := range []*workspace{one, two} {
			if src, _ := source.Resolve(a, ws.home, ws.state); src != adapter.SourceStore {
				t.Errorf("%s: %s takes it for one that is not stored", policy, ws.name)
			}
		}
	}
}

// After a sign-out of everything, a login that someone gets in a terminal is no
// business of hauth.
func TestTerminalSignInAfterSignOutOfAll(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, _ := pair(t)
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	one.put(t, a, "")
	must(t, one.sync.SignedOutOfAll(ctx, a.name, "a"))
	one.put(t, a, "a=mine")
	for range 2 {
		one.follow(t, a)
	}
	if here, stored := one.logins(t, a), inStore(t, st, a); here != "a=mine" || stored != "" {
		t.Errorf("one %q, stored %q", here, stored)
	}
}

// A sign-out of a login that is not hauth's concerns this workspace only.
func TestSignOutOfNothingOfOurs(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, two := pair(t)
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	one.put(t, a, "a=2")
	one.push(t, a.name, true)
	two.put(t, a, "a=3")
	two.follow(t, a) // a tie
	two.put(t, a, "")
	must(t, two.sync.SignedOutOfAll(ctx, a.name))
	for range 2 {
		two.follow(t, a)
		one.follow(t, a)
	}
	if here, there, stored := one.logins(t, a), two.logins(t, a), inStore(t, st, a); here != "a=2" || there != "" || stored != "a=2" {
		t.Errorf("one %q, two %q, stored %q", here, there, stored)
	}
}

// Old logins that come back after their day.
func TestOldLoginsComeBack(t *testing.T) {
	ctx := context.Background()
	const rotating, stable = adapter.RefreshRotating, adapter.RefreshStable
	for _, c := range []struct {
		name                 string
		policy               adapter.RefreshPolicy
		signOut              bool // one signs out of b, or else renews it
		seen                 bool // by two, before its file changes
		here                 string
		wantHere, wantStored string
	}{
		{"by hand, alone", rotating, true, true, "a=1 b=1", "a=1 b=1", "a=1"},
		{"by hand, alone", stable, true, true, "a=1 b=1", "a=1 b=1", "a=1"},
		{"beside a new one", rotating, true, true, "a=1 b=1 c=1", "a=1 c=1", "a=1 c=1"},
		{"renewed since", rotating, true, false, "a=1 b=2", "a=1", "a=1"},
		{"changed by someone", stable, true, false, "a=1 b=2", "a=1 b=2", "a=1 b=2"},
		{"two of them, replaced", rotating, false, true, "a=0 b=1", "a=1 b=3", "a=1 b=3"},
		{"older than what two had", rotating, false, false, "a=1 b=0", "a=1 b=3", "a=1 b=3"},
		{"older than what two had", stable, false, false, "a=1 b=0", "a=1 b=3", "a=1 b=3"},
	} {
		a := newServersAdapter(c.policy)
		st, _, one, two := pair(t)
		one.put(t, a, "a=0 b=0")
		must(t, one.sync.Adopt(ctx, a.name))
		one.put(t, a, "a=1 b=1")
		one.push(t, a.name, true)
		two.follow(t, a)
		if c.signOut {
			one.put(t, a, "a=1")
			must(t, one.sync.SignedOut(ctx, a.name, "b"))
		} else {
			one.put(t, a, "a=1 b=3")
			one.push(t, a.name, true)
		}
		if c.seen {
			two.follow(t, a)
		}
		two.put(t, a, c.here)
		for range 2 {
			two.follow(t, a)
		}
		if here, stored := two.logins(t, a), inStore(t, st, a); here != c.wantHere || stored != c.wantStored {
			t.Errorf("%s, %s: two %q, stored %q", c.name, c.policy, here, stored)
		}
	}
}

// A renewal that lost to a sign-in is an old login too, although the store never
// had it.
func TestLostRenewalComesBack(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, two := pair(t)
	one.put(t, a, "a=1 b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	two.put(t, a, "a=1 b=2")
	held, err := one.sync.Hold(ctx, a.name)
	must(t, err)
	one.put(t, a, "a=1 b=9")
	must(t, held.SignedIn(ctx, "b"))
	held.Release()
	two.follow(t, a)
	one.put(t, a, "a=1")
	must(t, one.sync.SignedOut(ctx, a.name, "b"))
	two.follow(t, a)
	two.put(t, a, "a=1 b=2 c=1")
	two.follow(t, a)
	if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=1 c=1" || stored != here {
		t.Errorf("two %q, stored %q", here, stored)
	}
}

// A late sign-out ends what others renewed of that login: the next sign-in is
// another one, also in a terminal.
func TestLateSignOutEndsRenewals(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	inner := file.New(t.TempDir())
	st := &down{Store: inner}
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, inner, "two")
	one.put(t, a, "a=1 b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	st.is = true
	one.put(t, a, "a=1")
	if err := one.sync.SignedOut(ctx, a.name, "b"); !errors.Is(err, errDown) {
		t.Error(err)
	}
	st.is = false
	one.follow(t, a)
	one.put(t, a, "a=1 b=9")
	one.push(t, a.name, true)
	two.put(t, a, "a=1 b=2") // from the login before
	two.follow(t, a)
	if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=1 b=9" || stored != here {
		t.Errorf("two %q, stored %q", here, stored)
	}
}

// The store and the workspaces remember the last logins, however many there were
// before.
func TestManyRenewals(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, two := pair(t)
	one.put(t, a, "a=0")
	must(t, one.sync.Adopt(ctx, a.name))
	for i := range 230 {
		one.put(t, a, fmt.Sprintf("a=%d", i+1))
		one.push(t, a.name, true)
		if _, err := two.sync.PushHarness(ctx, a.name, false); err != nil {
			t.Fatal(err)
		}
	}
	two.put(t, a, "a=228 c=1")
	two.follow(t, a)
	if here, stored := two.logins(t, a), inStore(t, st, a); here != "a=230 c=1" || stored != here {
		t.Errorf("two %q, stored %q", here, stored)
	}
	if b, _, _ := st.Get(ctx, "alice", a.name); len(b.Manifest.Past["a"]) > 200 {
		t.Errorf("%d old logins are kept", len(b.Manifest.Past["a"]))
	}
}

// hauth is killed in the last sign-out, which goes on at the next start.
func TestKilledInTheLastSignOut(t *testing.T) {
	ctx := context.Background()
	for _, policy := range []adapter.RefreshPolicy{adapter.RefreshRotating, adapter.RefreshStable} {
		a := newServersAdapter(policy)
		st, _, one, _ := pair(t)
		one.put(t, a, "a=1")
		must(t, one.sync.Adopt(ctx, a.name))
		must(t, one.sync.Leave(ctx, a.name, "a"))
		one.put(t, a, "")
		time.Sleep(11 * time.Millisecond) // the file is settled
		one.sync = one.with(st)
		one.run(t)
		eventually(t, "the store follows", func() bool { return inStore(t, st, a) == "" })
		if got := one.logins(t, a); got != "" {
			t.Errorf("%s: one has %q", policy, got)
		}
	}
}

// A store emptied from a workspace that is signed out: the next sign-in is for
// it too.
func TestDeleteWithNothingHere(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	_, _, one, two := pair(t)
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	one.put(t, a, "#nobody")
	one.follow(t, a)
	must(t, one.sync.DeleteHarness(ctx, a.name))
	two.put(t, a, "a=2")
	must(t, two.sync.Adopt(ctx, a.name))
	one.follow(t, a)
	if got := one.logins(t, a); got != "#nobody a=2" {
		t.Errorf("one has %q", got)
	}
}

// The store took a sign-out and did not say so. The next change does not pass
// either: the sign-out is not done a second time, on a newer login.
func TestSignOutIsDoneOnce(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	inner := file.New(t.TempDir())
	st := &moving{Store: inner}
	one, two := newWorkspace(t, st, "one"), newWorkspace(t, inner, "two")
	one.put(t, a, "a=1 b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	fail := func() error { return errDown }
	one.put(t, a, "a=1")
	st.after = fail
	if err := one.sync.SignedOut(ctx, a.name, "b"); !errors.Is(err, errDown) {
		t.Error(err)
	}
	one.put(t, a, "a=2")
	st.before = fail
	if _, err := one.sync.PushHarness(ctx, a.name, false); !errors.Is(err, errDown) {
		t.Error(err)
	}
	held, err := two.sync.Hold(ctx, a.name)
	must(t, err)
	two.put(t, a, "a=1 b=9")
	must(t, held.SignedIn(ctx, "b"))
	held.Release()
	for range 2 {
		one.follow(t, a)
		two.follow(t, a)
	}
	if there, stored := two.logins(t, a), inStore(t, inner, a); there != "a=2 b=9" || stored != there {
		t.Errorf("two %q, stored %q", there, stored)
	}
}

// The first sync after hauth 0.2.0 takes its record over, also with nothing to
// store: the login is hauth's whatever changes beside it, and fills a new store.
func TestUpgradeWithNothingToStore(t *testing.T) {
	a := newServersAdapter(adapter.RefreshStable)
	st, _, one, _ := pair(t)
	store020(t, st, a, "a=1")
	b, _, err := st.Get(context.Background(), "alice", a.name)
	must(t, err)
	must(t, source.SaveRestored(one.state, source.Record{Manifest: b.Manifest}))
	one.put(t, a, "#here a=1")
	one.follow(t, a)
	if src, detail := source.Resolve(a, one.home, one.state); src != adapter.SourceStore {
		t.Errorf("source %v: %s", src, detail)
	}
	empty := file.New(t.TempDir())
	one.sync = one.with(empty)
	one.follow(t, a)
	if got := inStore(t, empty, a); got != "#here a=1" {
		t.Errorf("the new store has %q", got)
	}
}

// Claude keeps the secrets of plugins beside its login. They are no login, and
// stay where they were typed.
func TestPluginSecrets(t *testing.T) {
	ctx := context.Background()
	a := registered(t, claude.New(common.Config{Home: t.TempDir(), StateDir: t.TempDir()}))
	const rel = ".claude/.credentials.json"
	login := func(token string) string { return `"claudeAiOauth":{"refreshToken":"` + token + `"}` }
	const secret = `"pluginSecrets":{"p":{"key":"s"}}`
	_, _, one, two := pair(t)
	one.write(t, rel, "{"+login("1")+"}")
	must(t, one.sync.Adopt(ctx, "claude"))
	two.write(t, rel, "{"+secret+"}")
	two.follow(t, a)
	has := func(ws *workspace, want string) {
		t.Helper()
		if got := strings.Join(strings.Fields(ws.read(rel)), ""); got != want {
			t.Errorf("%s has %s, want %s", ws.name, got, want)
		}
	}
	has(two, "{"+login("1")+","+secret+"}")

	// Typed while the login was renewed elsewhere.
	two.write(t, rel, "{"+login("1")+"}")
	two.follow(t, a)
	one.write(t, rel, "{"+login("2")+"}")
	one.follow(t, a)
	two.write(t, rel, "{"+login("1")+","+secret+"}")
	two.follow(t, a)
	has(two, "{"+login("2")+","+secret+"}")

	// Typed after a sign-out in a terminal.
	must(t, os.Remove(filepath.Join(two.home, rel)))
	two.follow(t, a)
	two.write(t, rel, "{"+secret+"}")
	two.follow(t, a)
	one.follow(t, a)
	has(one, "{"+login("2")+"}")
	has(two, "{"+secret+"}")
}

// `hauth login` runs beside the agent of the same home, which stores the new
// login first. It is a sign-in still, and ends what others renewed.
func TestSignInStoredByTheAgent(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, two := pair(t)
	one.put(t, a, "a=1")
	must(t, one.sync.Adopt(ctx, a.name))
	two.follow(t, a)
	two.put(t, a, "a=1r")
	held, err := one.with(st).Hold(ctx, a.name)
	must(t, err)
	one.put(t, a, "a=2")
	one.push(t, a.name, true)
	must(t, held.SignedIn(ctx, "a"))
	held.Release()
	two.follow(t, a)
	if got := two.logins(t, a); got != "a=2" {
		t.Errorf("two has %q", got)
	}
	if pushed, err := one.sync.PushHarness(ctx, a.name, true); err != nil || pushed {
		t.Errorf("stored once more: %v, %v", pushed, err)
	}
}

// All is signed out while a sign-in to one server runs, which writes back the
// other login that it had read.
func TestSignOutOfAllDuringASignIn(t *testing.T) {
	ctx := context.Background()
	a := newServersAdapter(adapter.RefreshRotating)
	st, _, one, _ := pair(t)
	one.put(t, a, "a=1 b=1")
	must(t, one.sync.Adopt(ctx, a.name))
	held, err := one.sync.Hold(ctx, a.name)
	must(t, err)
	one.put(t, a, "")
	must(t, one.sync.SignedOutOfAll(ctx, a.name, "a", "b"))
	one.put(t, a, "a=2 b=1")
	must(t, held.SignedIn(ctx, "a"))
	held.Release()
	one.follow(t, a)
	if got, stored := one.logins(t, a), inStore(t, st, a); got != "a=2" || stored != got {
		t.Errorf("one has %q, stored %q", got, stored)
	}
}
