package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/fake"
	"github.com/aslafy-z/hauth/internal/adapter/glab"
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

// Signing out of one server leaves the others, and the last one is a full
// sign-out.
func TestLogoutHost(t *testing.T) {
	for _, k := range []string{"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN"} {
		t.Setenv(k, "")
	}
	home := t.TempDir()
	file := filepath.Join(home, ".config", "glab-cli", "config.yml")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	signedIn := func(hosts ...string) {
		content := "hosts:\n"
		for _, h := range hosts {
			content += "    " + h + ":\n        token: x\n        user: me\n"
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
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
	adapter.Register(glab.New(cfg))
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
