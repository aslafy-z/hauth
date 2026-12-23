package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/fake"
	"github.com/aslafy-z/hauth/internal/adapter/glab"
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
type glabOf struct{ adapter.Hosted }

func useGlab(cfg common.Config) {
	inner := glab.New(cfg).(adapter.Hosted)
	if a, ok := adapter.Get("glab"); ok {
		a.(*glabOf).Hosted = inner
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

// Another machine keeps the login fresh: this one may have an old copy, and
// must not put it, or nothing, in the place of the stored one.
func TestLogoutHostLeavesOthersCredentials(t *testing.T) {
	for _, k := range []string{"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN"} {
		t.Setenv(k, "")
	}
	ctx := context.Background()
	st := file.New(t.TempDir())
	machine := func(name string) (*App, common.Config) {
		cfg := common.Config{Home: t.TempDir(), StateDir: t.TempDir(), Runner: func(context.Context, string, ...string) (string, string, int, error) {
			t.Error("a sign-out ran")
			return "", "", 1, nil
		}}
		s := syncer.New(syncer.Config{Store: st, User: "me", Instance: name, Home: cfg.Home, StateDir: cfg.StateDir, TTL: time.Minute})
		return New(Config{Home: cfg.Home, StateDir: cfg.StateDir, Syncer: s}), cfg
	}
	one, oneCfg := machine("one")
	two, twoCfg := machine("two")
	path := filepath.Join(oneCfg.Home, ".config", "glab-cli", "config.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("hosts:\n    gitlab.com:\n        token: x\n        user: me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	useGlab(oneCfg)
	if held, _, err := one.cfg.Syncer.Leases().EnsureHolder(ctx, "glab"); err != nil || !held {
		t.Fatal(held, err)
	}
	if err := one.cfg.Syncer.Adopt(ctx, "glab"); err != nil {
		t.Fatal(err)
	}
	useGlab(twoCfg)
	if err := two.cfg.Syncer.RestoreAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := two.LogoutHost(ctx, "glab", "gitlab.com"); err == nil || !strings.Contains(err.Error(), "owned by one") {
		t.Errorf("LogoutHost: %v", err)
	}
	if err := two.Logout(ctx, "glab"); err == nil {
		t.Error("Logout went through")
	}
	if _, _, _, err := st.Get(ctx, "me", "glab"); err != nil {
		t.Errorf("the store: %v", err)
	}
}
