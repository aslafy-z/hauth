package app

import (
	"context"
	"errors"
	"github.com/aslafy-z/hauth/internal/adapter/claude"
	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/session"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/fake"
	"github.com/aslafy-z/hauth/internal/adapter/glab"
	"github.com/aslafy-z/hauth/internal/store"
	"github.com/aslafy-z/hauth/internal/store/file"
	"github.com/aslafy-z/hauth/internal/syncer"
)

// Check must serve a fresh expensive result from cache unless forced, so
// page loads can fan out checks without re-running probes that cost a
// network or model call.
func TestCheckServesFreshExpensiveFromCache(t *testing.T) {
	cfg := common.Config{Home: t.TempDir(), StateDir: t.TempDir()}
	if _, ok := adapter.Get("fake"); !ok {
		adapter.Register(fake.New(cfg, "/nonexistent/fakecli"))
	}
	a := New(Config{Home: cfg.Home, StateDir: cfg.StateDir})
	a.status["fake"] = cachedStatus{
		st:        adapter.Status{Source: adapter.SourceStore, Valid: adapter.ValidityValid, CheckedAt: time.Now()},
		at:        time.Now(),
		expensive: true,
	}

	v, err := a.Check(context.Background(), "fake", false)
	if err != nil {
		t.Fatal(err)
	}
	if v.Validity != adapter.ValidityValid.String() || v.Source != adapter.SourceStore.String() {
		t.Fatalf("cached result not served: %+v", v)
	}

	// force bypasses the cache: with an empty home the probe finds nothing.
	v, err = a.Check(context.Background(), "fake", true)
	if err != nil {
		t.Fatal(err)
	}
	if v.Source != adapter.SourceNone.String() {
		t.Fatalf("force did not re-probe: %+v", v)
	}
}

// glabOf is the glab adapter of whichever machine a test is on: adapters are
// registered once.
type glabOf struct{ glabAdapter }

type glabAdapter interface {
	adapter.Hosted
	adapter.Renewer
	adapter.LoginReader
}

func useGlab(cfg common.Config) {
	inner := glab.New(cfg).(glabAdapter)
	if a, ok := adapter.Get("glab"); ok {
		a.(*glabOf).glabAdapter = inner
		return
	}
	adapter.Register(&glabOf{inner})
}

// Signing out of one server leaves the others, and the last one is a full
// sign-out.
func TestLogoutHost(t *testing.T) {
	for _, k := range []string{"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN"} {
		t.Setenv(k, "")
	}
	home := t.TempDir()
	path := filepath.Join(home, ".config", "glab-cli", "config.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	signedIn := func(hosts ...string) {
		content := "hosts:\n"
		for _, h := range hosts {
			content += "    " + h + ":\n        token: x\n        user: me\n"
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var left []string
	cfg := common.Config{Home: home, StateDir: t.TempDir(), Runner: func(_ context.Context, _ string, args ...string) (string, string, int, error) {
		if args[1] == "logout" {
			left = slices.DeleteFunc(left, func(h string) bool { return h == args[len(args)-1] })
			signedIn(left...)
		}
		return "", "", 0, nil
	}}
	useGlab(cfg)
	a := New(Config{Home: cfg.Home, StateDir: cfg.StateDir})
	left = []string{"gitlab.com", "gitlab.example.com"}
	signedIn(left...)
	ctx := context.Background()
	if err := a.LogoutHost(ctx, "glab", "other.example.com"); err == nil {
		t.Error("signed out of a server that was not signed in to")
	}
	v, err := a.Check(ctx, "glab", true)
	if err != nil || len(v.Hosts) != 2 || v.DefaultHost != "gitlab.com" {
		t.Errorf("view: %+v, %v", v, err)
	}
	for want := 1; want >= 0; want-- {
		if err := a.LogoutHost(ctx, "glab", left[0]); err != nil {
			t.Fatal(err)
		}
		if v, _ := a.Check(ctx, "glab", true); len(v.Hosts) != want || (v.Source == adapter.SourceNone.String()) != (want == 0) {
			t.Errorf("%d left: %+v", want, v)
		}
	}
}

// A workspace signs out while another one runs, and that one follows.
func TestSignOutBesideAnotherWorkspace(t *testing.T) {
	noGlabEnv(t)
	ctx := context.Background()
	st := file.New(t.TempDir())
	var one *glabMachine
	one = newGlabMachine(t, st, "one", func(_ context.Context, _ string, args ...string) (string, string, int, error) {
		if args[1] == "logout" {
			one.write(t, "git.example.com", "b")
		}
		return "", "", 0, nil
	})
	two := newGlabMachine(t, st, "two", nil)
	two.write(t, "gitlab.com", "a", "git.example.com", "b")
	if err := two.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan error)
	go func() { done <- two.cfg.Syncer.Run(run) }()
	defer func() { stop(); <-done }()
	if err := one.cfg.Syncer.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := one.LogoutHost(ctx, "glab", "gitlab.com"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the other one follows", func() bool { return two.has("git.example.com=b") })
}

// glabMachine is a workspace signed in to gitlab.com as told, with glab's file.
type glabMachine struct {
	*App
	home, file string
}

func newGlabMachine(t *testing.T, st store.Store, name string, run common.Runner) *glabMachine {
	t.Helper()
	cfg := common.Config{Home: t.TempDir(), StateDir: t.TempDir(), Runner: run}
	s := syncer.New(syncer.Config{Store: st, User: "me", Instance: name, Home: cfg.Home, StateDir: cfg.StateDir,
		Poll: 20 * time.Millisecond, Debounce: 10 * time.Millisecond})
	m := &glabMachine{New(Config{Home: cfg.Home, StateDir: cfg.StateDir, Syncer: s, Logf: t.Logf}), cfg.Home, filepath.Join(cfg.Home, ".config", "glab-cli", "config.yml")}
	if err := os.MkdirAll(filepath.Dir(m.file), 0o700); err != nil {
		t.Fatal(err)
	}
	if name == "one" {
		useGlab(cfg)
	}
	return m
}

func (m *glabMachine) write(t *testing.T, tokens ...string) {
	t.Helper()
	content := "hosts:\n"
	for i := 0; i < len(tokens); i += 2 {
		content += "    " + tokens[i] + ":\n        token: " + tokens[i+1] + "\n        user: me\n"
	}
	if err := os.WriteFile(m.file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (m *glabMachine) has(tokens string) bool {
	data, _ := os.ReadFile(m.file)
	var got []string
	for _, e := range glab.Logins(data) {
		got = append(got, e.Host+"="+e.Fields["token"])
	}
	slices.Sort(got)
	return strings.Join(got, " ") == tokens
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not in 10 s: " + what)
		}
	}
}

func noGlabEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN"} {
		t.Setenv(k, "")
	}
}

// glab writes back at the end of a sign-in the logins it read at the start. One
// that another workspace renewed in between stays renewed.
func TestSignInKeepsWhatIsRenewedMeanwhile(t *testing.T) {
	noGlabEnv(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(`#!/bin/sh
file="$HOME/.config/glab-cli/config.yml"
old=$(cat "$file")
touch "$HOME/started"
while [ ! -e "$HOME/go" ]; do sleep 0.02; done
printf '%s\n    git.example.com:\n        token: new\n        user: me\n' "$old" >"$file"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	st := file.New(t.TempDir())
	ran := func(context.Context, string, ...string) (string, string, int, error) { return "", "", 0, nil }
	one, two := newGlabMachine(t, st, "one", ran), newGlabMachine(t, st, "two", ran)
	one.write(t, "gitlab.com", "v1")
	if err := one.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- one.cfg.Syncer.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	}()
	renew := func(token string) {
		t.Helper()
		if err := two.cfg.Syncer.RestoreAll(ctx); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(two.file)
		if err := os.WriteFile(two.file, []byte(strings.Replace(string(data), "token: v", "token: v"+token, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if pushed, err := two.cfg.Syncer.PushHarness(ctx, "glab", false); err != nil || !pushed {
			t.Fatalf("renewed: %v, %v", pushed, err)
		}
	}

	if _, err := one.StartLogin(ctx, "glab", "git.example.com", "device"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "glab runs", func() bool { _, err := os.Stat(filepath.Join(one.home, "started")); return err == nil })
	renew("2")
	time.Sleep(200 * time.Millisecond) // ten looks at the store
	if !one.has("gitlab.com=v1") {
		t.Error("the file changed below glab")
	}
	if err := os.WriteFile(filepath.Join(one.home, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both logins are here", func() bool { return one.has("git.example.com=new gitlab.com=v21") })
	eventually(t, "both are stored", func() bool {
		return two.cfg.Syncer.RestoreAll(ctx) == nil && two.has("git.example.com=new gitlab.com=v21")
	})
	renew("3")
	eventually(t, "one follows again", func() bool { return one.has("git.example.com=new gitlab.com=v321") })
}

// The logins that stay are the stored ones when another workspace renewed them.
func TestLogoutHostKeepsWhatIsRenewed(t *testing.T) {
	noGlabEnv(t)
	ctx := context.Background()
	st := file.New(t.TempDir())
	var one *glabMachine
	one = newGlabMachine(t, st, "one", func(_ context.Context, _ string, args ...string) (string, string, int, error) {
		if args[1] == "logout" {
			one.write(t, "gitlab.com", "v1")
		}
		return "", "", 0, nil
	})
	two := newGlabMachine(t, st, "two", nil)
	one.write(t, "gitlab.com", "v1", "git.example.com", "x")
	if err := one.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	if err := two.cfg.Syncer.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	two.write(t, "gitlab.com", "v2", "git.example.com", "x")
	if pushed, err := two.cfg.Syncer.PushHarness(ctx, "glab", false); err != nil || !pushed {
		t.Fatal(pushed, err)
	}
	if err := one.LogoutHost(ctx, "glab", "git.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := two.cfg.Syncer.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if !one.has("gitlab.com=v2") || !two.has("gitlab.com=v2") {
		a, _ := os.ReadFile(one.file)
		b, _ := os.ReadFile(two.file)
		t.Errorf("one:\n%s\ntwo:\n%s", a, b)
	}
}

// glab may say that the sign-in worked before it writes its file.
func TestSignInWrittenAtTheEnd(t *testing.T) {
	noGlabEnv(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(`#!/bin/sh
echo "Logged in as me"
sleep 2.5
printf 'hosts:\n    git.example.com:\n        token: new\n        user: me\n' >"$HOME/.config/glab-cli/config.yml"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx := context.Background()
	st := file.New(t.TempDir())
	ran := func(context.Context, string, ...string) (string, string, int, error) { return "", "", 0, nil }
	one, two := newGlabMachine(t, st, "one", ran), newGlabMachine(t, st, "two", ran)
	if _, err := one.StartLogin(ctx, "glab", "git.example.com", "device"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the login is stored", func() bool {
		return two.cfg.Syncer.RestoreAll(ctx) == nil && two.has("git.example.com=new")
	})
}

// The stored login does not come back while the CLI signs out.
func TestLogoutWhileSyncing(t *testing.T) {
	noGlabEnv(t)
	ctx := context.Background()
	st := file.New(t.TempDir())
	var one *glabMachine
	one = newGlabMachine(t, st, "one", func(_ context.Context, _ string, args ...string) (string, string, int, error) {
		if args[1] == "logout" {
			if err := os.WriteFile(one.file, nil, 0o600); err != nil { // as if it got lost
				t.Error(err)
			}
			time.Sleep(20 * time.Millisecond)
			ad, _ := adapter.Get("glab")
			if err := one.cfg.Syncer.Follow(ctx, ad); err != nil {
				t.Error(err)
			}
		}
		return "", "", 0, nil
	})
	one.write(t, "gitlab.com", "v1")
	if err := one.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	if err := one.Logout(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	if !one.has("") {
		t.Error("still signed in")
	}
	if _, _, err := st.Get(ctx, "me", "glab"); !errors.Is(err, store.ErrDeleted) {
		t.Errorf("the store: %v", err)
	}
}

// Signing out of a login that is not from hauth does not bring the stored one.
func TestLogoutOfAnotherLogin(t *testing.T) {
	noGlabEnv(t)
	ctx := context.Background()
	st := file.New(t.TempDir())
	out := func(m **glabMachine) common.Runner {
		return func(_ context.Context, _ string, args ...string) (string, string, int, error) {
			if args[1] == "logout" {
				(*m).write(t)
			}
			return "", "", 0, nil
		}
	}
	var one *glabMachine
	one = newGlabMachine(t, st, "one", out(&one))
	two := newGlabMachine(t, st, "two", nil)
	two.write(t, "gitlab.com", "stored")
	if err := two.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	one.write(t, "gitlab.com", "mine")
	if err := one.Logout(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	ad, _ := adapter.Get("glab")
	time.Sleep(11 * time.Millisecond)
	if err := one.cfg.Syncer.Follow(ctx, ad); err != nil || !one.has("") {
		data, _ := os.ReadFile(one.file)
		t.Errorf("%v:\n%s", err, data)
	}
	if err := two.cfg.Syncer.RestoreAll(ctx); err != nil || !two.has("gitlab.com=stored") {
		t.Errorf("two lost its login: %v", err)
	}
}

// A login that two workspaces disagree on is no reason to keep another one.
func TestLogoutHostBesideATie(t *testing.T) {
	noGlabEnv(t)
	ctx := context.Background()
	for _, whole := range []bool{false, true} {
		st := file.New(t.TempDir())
		left := []string{"gitlab.com", "v3"}
		var one *glabMachine
		one = newGlabMachine(t, st, "one", func(_ context.Context, _ string, args ...string) (string, string, int, error) {
			if args[1] == "logout" {
				one.write(t, left...)
			}
			return "", "", 0, nil
		})
		two := newGlabMachine(t, st, "two", nil)
		one.write(t, "gitlab.com", "v1", "git.example.com", "x")
		if err := one.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
			t.Fatal(err)
		}
		follow := func() {
			t.Helper()
			ad, _ := adapter.Get("glab")
			for _, m := range []*glabMachine{two, one} {
				time.Sleep(11 * time.Millisecond)
				if err := m.cfg.Syncer.Follow(ctx, ad); err != nil {
					t.Error(err)
				}
			}
		}
		follow()
		two.write(t, "gitlab.com", "v2", "git.example.com", "x")
		one.write(t, "gitlab.com", "v3", "git.example.com", "x")
		follow()
		want := "gitlab.com=v3"
		var err error
		if whole {
			left, want = nil, ""
			err = one.Logout(ctx, "glab")
		} else {
			err = one.LogoutHost(ctx, "glab", "git.example.com")
		}
		if err != nil {
			t.Fatal(err)
		}
		follow()
		follow()
		if !one.has(want) || !two.has("gitlab.com=v2") {
			a, _ := os.ReadFile(one.file)
			b, _ := os.ReadFile(two.file)
			t.Errorf("all of them %v, one:\n%s\ntwo:\n%s", whole, a, b)
		}
	}
}

// noDelete is a store that cannot delete for now.
type noDelete struct {
	store.Store
	down atomic.Bool
}

func (s *noDelete) Delete(ctx context.Context, user, harness string, last bundle.Manifest) error {
	if s.down.Load() {
		return errors.New("stale NFS handle")
	}
	return s.Store.Delete(ctx, user, harness, last)
}

// A sign-out holds here when the store fails, and the store follows later.
func TestLogoutWithoutStore(t *testing.T) {
	noGlabEnv(t)
	ctx := context.Background()
	st := &noDelete{Store: file.New(t.TempDir())}
	var one *glabMachine
	one = newGlabMachine(t, st, "one", func(_ context.Context, _ string, args ...string) (string, string, int, error) {
		if args[1] == "logout" {
			one.write(t)
		}
		return "", "", 0, nil
	})
	one.write(t, "gitlab.com", "v1")
	if err := one.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	st.down.Store(true)
	if err := one.Logout(ctx, "glab"); err == nil || !strings.Contains(err.Error(), "still has it for now") {
		t.Errorf("got %v", err)
	}
	ad, _ := adapter.Get("glab")
	time.Sleep(11 * time.Millisecond)
	if err := one.cfg.Syncer.Follow(ctx, ad); err == nil || !one.has("") {
		t.Errorf("signed in again, %v", err)
	}
	st.down.Store(false)
	if err := one.cfg.Syncer.Follow(ctx, ad); err != nil || !one.has("") {
		t.Errorf("signed in again, %v", err)
	}
	if _, _, err := st.Get(ctx, "me", "glab"); !errors.Is(err, store.ErrDeleted) {
		t.Errorf("the store: %v", err)
	}
}

// A sign-in that does not start leaves the logins free to follow the store.
func TestSignInThatDoesNotStart(t *testing.T) {
	noGlabEnv(t)
	t.Setenv("PATH", t.TempDir())
	ctx := context.Background()
	st := file.New(t.TempDir())
	ran := func(context.Context, string, ...string) (string, string, int, error) { return "", "", 0, nil }
	one, two := newGlabMachine(t, st, "one", ran), newGlabMachine(t, st, "two", ran)
	two.write(t, "gitlab.com", "v1")
	if err := two.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	if _, err := one.StartLogin(ctx, "glab", "git.example.com", "device"); err == nil {
		t.Fatal("started without glab")
	}
	two.write(t, "gitlab.com", "v2")
	if pushed, err := two.cfg.Syncer.PushHarness(ctx, "glab", false); err != nil || !pushed {
		t.Fatal(pushed, err)
	}
	ad, _ := adapter.Get("glab")
	time.Sleep(11 * time.Millisecond)
	if err := one.cfg.Syncer.Follow(ctx, ad); err != nil || !one.has("gitlab.com=v2") {
		t.Errorf("one does not follow: %v", err)
	}
}

// A token made for scripts is no sign-in: the login here stays where it is.
func TestTokenForScripts(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		t.Setenv(k, "")
	}
	home, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nwhile [ ! -e \"$HOME/go\" ]; do sleep 0.02; done\necho sk-ant-oat01\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if _, ok := adapter.Get("claude"); !ok {
		adapter.Register(claude.New(common.Config{Home: home, StateDir: t.TempDir()}))
	}
	login := filepath.Join(home, ".claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(login), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, []byte(`{"claudeAiOauth":{"refreshToken":"mine"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st := file.New(t.TempDir())
	cfg := Config{Home: home, StateDir: t.TempDir(), Logf: t.Logf}
	cfg.Syncer = syncer.New(syncer.Config{Store: st, User: "me", Instance: "one", Home: home, StateDir: cfg.StateDir})
	a := New(cfg)
	id, err := a.StartLogin(context.Background(), "claude", "", "token")
	if err != nil {
		t.Fatal(err)
	}
	// What another workspace stores comes here meanwhile.
	ad, _ := adapter.Get("claude")
	b, err := bundle.Build("claude", "two", map[string][]byte{".claude/.credentials.json": []byte(`{"claudeAiOauth":{"refreshToken":"stored"}}`)}, ad.IdentityPaths())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(context.Background(), "me", "claude", b, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(login); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Syncer.Follow(context.Background(), ad); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(login); !strings.Contains(string(data), "stored") {
		t.Errorf("the login did not come: %s", data)
	}
	if err := os.WriteFile(login, []byte(`{"claudeAiOauth":{"refreshToken":"mine"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.needs.needs = map[string]*lasting{"login claude": {}}
	if err := os.WriteFile(filepath.Join(home, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the command ends", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		state, _ := a.sessions[id].State()
		return state == session.StateSucceeded
	})
	time.Sleep(100 * time.Millisecond)
	if _, rev, err := st.Get(context.Background(), "me", "claude"); err != nil || rev != "1" {
		t.Errorf("the login of this machine is stored: rev %s, %v", rev, err)
	}
	if len(a.needs.needs) != 1 {
		t.Error("the need for a sign-in is forgotten")
	}
}
