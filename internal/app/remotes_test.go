package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/claude"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/fake"
	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/session"
)

// Opening a terminal must not interrupt the preparation of the same agent.
func TestPreparationIsNotReplaced(t *testing.T) {
	a := newApp(t, Config{Home: t.TempDir(), StateDir: t.TempDir()})
	ctx := context.Background()
	id, err := a.startTool(ctx, "claude-web-1", adapter.Method{ID: "create", Argv: []string{"sleep", "30"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	shell := adapter.Method{ID: "shell", Argv: []string{"true"}}
	if _, err := a.startTool(ctx, "claude-web-1", shell, nil); err == nil {
		t.Error("replaced a running preparation")
	}
	a.mu.Lock()
	s := a.sessions[id]
	a.mu.Unlock()
	if err := a.CancelSession(ctx, id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("still running")
	}
	if _, err := a.startTool(ctx, "claude-web-1", shell, nil); err != nil {
		t.Error(err)
	}
}

func TestClaudeIsAnsweredOnce(t *testing.T) {
	a := newApp(t, Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf, Remotes: remote.New(remote.Config{Home: t.TempDir()})})
	ask := func() []remote.Remote {
		return []remote.Remote{
			{ID: "claude-a", AsksConsent: true},
			{ID: "claude-b", AsksConsent: true},
			{ID: "claude-c", AsksConsent: true, NeedsLogin: true},
		}
	}
	first := ask()
	a.answerClaude(first)
	if !first[0].Starting || !first[1].Starting || first[0].AsksConsent || first[1].AsksConsent {
		t.Errorf("not answered: %+v", first[:2])
	}
	if !first[2].AsksConsent || first[2].Starting {
		t.Errorf("answered without a login: %+v", first[2])
	}
	// These agents do not exist, so the answer fails.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		a.mu.Lock()
		busy := a.answering
		a.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still answering")
		}
	}
	second := ask()[:1]
	a.answerClaude(second)
	if !second[0].AsksConsent || second[0].Starting {
		t.Errorf("answered again right after a failure: %+v", second[0])
	}
}

func TestLastWords(t *testing.T) {
	for in, want := range map[string]string{
		"": "",
		"cloning\r\n\x1b[31merror: no access\x1b[0m\r\n\r\n":                                             "no access",
		"Error: Failed to install\r\nTelemetrySafeError: no answer\r\nTry running \"claude doctor\"\r\n": "no answer",
		"one\r\ntwo\r\n":         "two",
		strings.Repeat("é", 400): strings.Repeat("é", 300) + "…",
	} {
		if got := lastWords([]byte(in)); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestRefusal(t *testing.T) {
	const link = "https://claude.ai/oauth/authorize?code=true"
	transcript, err := os.ReadFile("../../testdata/claude-auth-login.txt")
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"": "",
		"Visit: " + link + "\r\nPaste code here if prompted > ":                                                  "",
		"Paste code here if prompted > Invalid code.\r\nerror: claude exited with 1\r\nerror: exit status 1\r\n": "Invalid code.",
		"error: could not download glab: no answer\r\n":                                                          "could not download glab: no answer",
		string(transcript): "That code wasn't accepted. It may be incomplete, expired, already used, or from an earlier sign-in attempt. Sign in again to get a new code.",
	} {
		if got := refusal([]byte(in), link); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestOnlyAFailedSetupRunsAgain(t *testing.T) {
	m, home := newRemotes(t, func() error { return nil })
	a := newApp(t, Config{Home: home, StateDir: t.TempDir(), Logf: t.Logf, Remotes: m})
	if _, err := a.RemoteSession(t.Context(), "claude-x", "retry", remote.SignIn{}); err == nil {
		t.Error("nothing was set up")
	}
	count := filepath.Join(t.TempDir(), "runs")
	setup := adapter.Method{ID: "create", Title: "shop", Argv: []string{"sh", "-c", "echo run >>" + count + "; echo error: no network; exit 1"}}
	for range 2 {
		id, err := a.startTool(t.Context(), "claude-x", setup, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-a.sessions[id].Done()
		if id, err = a.RemoteSession(t.Context(), "claude-x", "retry", remote.SignIn{}); err != nil {
			t.Fatal(err)
		}
		<-a.sessions[id].Done()
	}
	if data, _ := os.ReadFile(count); strings.Count(string(data), "run") != 4 {
		t.Errorf("ran %q", data)
	}
	if v := a.Remotes(t.Context()).Sessions["claude-x"]; v.Title != "shop" || v.Error != "no network" {
		t.Errorf("the page reads %+v", v)
	}
	if err := a.RemoveRemote(t.Context(), "claude-x", false); err != nil {
		t.Errorf("remove what never became an agent: %v", err)
	}
	if _, there := a.Remotes(t.Context()).Sessions["claude-x"]; there {
		t.Error("the failed setup is still there")
	}
	if err := a.RemoveRemote(t.Context(), "claude-x", false); err == nil {
		t.Error("removed nothing")
	}
}

func TestNothingEndsAnUpdate(t *testing.T) {
	a := newApp(t, Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf})
	id, err := a.startTool(t.Context(), "claude-x", adapter.Method{ID: "update", Argv: []string{"sleep", "60"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.startTool(t.Context(), "claude-x", adapter.Method{ID: "shell", Argv: []string{"true"}}, nil); err == nil {
		t.Error("a terminal took its place")
	}
	a.sessions[id].Cancel() // by its owner
	<-a.sessions[id].Done()
	if _, err := a.startTool(t.Context(), "claude-x", adapter.Method{ID: "shell", Argv: []string{"true"}}, nil); err != nil {
		t.Errorf("after it: %v", err)
	}
}

func TestOneSessionPerSlot(t *testing.T) {
	a := newApp(t, Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf})
	var started []*session.Session
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, s, err := a.begin(t.Context(), "claude-x", adapter.Method{ID: "shell", Argv: []string{"sleep", "60"}}, nil)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			started = append(started, s)
		})
	}
	wg.Wait()
	last := a.sessions[a.byHarness["claude-x"]]
	for _, s := range started {
		if s != last {
			ends(t, s)
		}
	}
	if state, _ := last.State(); state != session.StateRunning || len(a.sessions) != 1 {
		t.Errorf("the last one is %s, of %d", state, len(a.sessions))
	}

	open := map[string]string{"claude-x": a.byHarness["claude-x"]}
	a.endRemoved(open, []remote.Remote{{ID: "claude-x"}})
	if state, _ := last.State(); state != session.StateRunning {
		t.Error("its agent is still there")
	}
	a.endRemoved(open, nil)
	ends(t, last)
	if len(a.sessions)+len(a.byHarness)+len(a.artifacts) != 0 {
		t.Errorf("kept %v, %v", a.sessions, a.byHarness)
	}
}

// Codex and opencode have one agent each, with the name of their account.
func TestRemovedAgentWithTheNameOfItsCLI(t *testing.T) {
	if _, ok := adapter.Get("fake"); !ok {
		adapter.Register(fake.New(common.Config{Home: t.TempDir(), StateDir: t.TempDir()}, "/nonexistent/fakecli"))
	}
	for method, stays := range map[string]bool{"remote": false, "update": false, "create": true, "install": true, "device": true} {
		a := newApp(t, Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf})
		id, err := a.startTool(t.Context(), "fake", adapter.Method{ID: method, Argv: []string{"sleep", "60"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		s := a.sessions[id]
		a.endRemoved(map[string]string{"fake": id}, nil)
		if !stays {
			ends(t, s)
		} else if state, _ := s.State(); state != session.StateRunning {
			t.Errorf("%s: %s", method, state)
		}
		s.Cancel()
	}
}

func ends(t *testing.T, s *session.Session) {
	t.Helper()
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("a session runs on, out of reach")
	}
}

func TestSetupsEndCleanly(t *testing.T) {
	a := newApp(t, Config{Home: t.TempDir(), StateDir: t.TempDir()})
	done := filepath.Join(t.TempDir(), "done")
	m := adapter.Method{ID: "create", Grace: 5 * time.Second,
		Argv: []string{"sh", "-c", "trap 'sleep .3; touch " + done + "; exit 1' TERM; echo ready; while :; do sleep .05; done"}}
	id, err := a.startTool(t.Context(), "claude-x", m, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if strings.Contains(string(a.sessions[id].Ring()), "ready") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	a.endSetups()
	if _, err := os.Stat(done); err != nil {
		t.Error("the setup had no time to put things back")
	}
}

// newRemotes is a Manager that reaches neither the systemd nor the podman of
// the machine that runs the tests.
func newRemotes(t *testing.T, podman func() error) (*remote.Manager, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "podman"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	return remote.New(remote.Config{Home: home, Self: "/usr/local/bin/hauth",
		Runner: func(context.Context, string, ...string) (string, string, int, error) { return "", "", 0, nil },
		Stream: func(context.Context, io.Writer, string, string, ...string) error { return podman() },
		Install: func(_ context.Context, harness string, _ func(string, ...any)) error {
			return errors.New("a test tried to install " + harness)
		},
	}), home
}

func TestNewAgentLeavesTheOneThatExists(t *testing.T) {
	m, home := newRemotes(t, func() error { return nil })
	a := newApp(t, Config{Home: home, StateDir: t.TempDir(), Logf: t.Logf, Remotes: m})
	req := kiosk.RemoteRequest{Harness: "claude", Dir: "shop", Place: remote.PlaceHost, Access: remote.AccessAsk, TrustFolder: true}
	id, _, err := a.AddRemote(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	access := func() string {
		list, err := m.List(t.Context())
		if err != nil || len(list) != 1 {
			t.Fatalf("%+v, %v", list, err)
		}
		return list[0].Access
	}
	req.Access = remote.AccessFull
	if got, _, err := a.AddRemote(t.Context(), req); !errors.Is(err, errHasAgent) || got != id || access() != remote.AccessAsk {
		t.Errorf("a new one on its project: %q, %v, now %s", got, err, access())
	}
	req.Change = true
	if _, _, err := a.AddRemote(t.Context(), req); err != nil || access() != remote.AccessFull {
		t.Errorf("a change: %v, now %s", err, access())
	}
}

func TestAPageThatSawAnAgentAwayHearsItIsBack(t *testing.T) {
	m, home := newRemotes(t, func() error { return nil })
	a := newApp(t, Config{Home: home, StateDir: t.TempDir(), Logf: t.Logf, Remotes: m})
	if _, _, err := a.AddRemote(t.Context(), kiosk.RemoteRequest{Harness: "claude", Dir: "shop", Place: remote.PlaceHost, Access: remote.AccessAsk, TrustFolder: true}); err != nil {
		t.Fatal(err)
	}
	away := looks(a.Remotes(t.Context()).Remotes)
	if a.outdated(away, away) {
		t.Error("a page that shows what is there is told to look again")
	}
	const back = "as it was"
	a.Remotes(t.Context())
	if !a.outdated(back, back) {
		t.Error("the page still shows the agent away")
	}
	if a.outdated(back, back) {
		t.Error("told twice")
	}
	if !a.outdated(away, back) {
		t.Error("a change since the last check goes unsaid")
	}
}

func TestRemoveForgetsAll(t *testing.T) {
	broken := error(nil)
	m, home := newRemotes(t, func() error { return broken })
	a := newApp(t, Config{Home: home, StateDir: t.TempDir(), Logf: t.Logf, Remotes: m})
	id, err := m.Add(t.Context(), remote.Spec{Harness: "claude", Dir: "shop", Place: remote.PlaceContainer}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// Changing its settings failed.
	setup, err := a.startTool(t.Context(), id, adapter.Method{ID: "create", Argv: []string{"false"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ends(t, a.sessions[setup])

	broken = errors.New("no podman")
	if _, left := errors.AsType[*remote.LeftError](a.RemoveRemote(t.Context(), id, false)); !left || !m.Has(id) || a.byHarness[id] == "" {
		t.Errorf("not told that its container stays, or forgotten: %v", m.Has(id))
	}
	if err := a.RemoveRemote(t.Context(), id, true); err != nil || m.Has(id) {
		t.Errorf("forced: %v", err)
	}
	if a.byHarness[id] != "" || len(a.sessions) != 0 {
		t.Error("it shows as an agent whose setup failed")
	}
}

// A server keeps its login in memory. Those that worked with the one that
// ended start again, and only those.
func TestSignOutReachesTheAgents(t *testing.T) {
	for _, k := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"} {
		t.Setenv(k, "")
	}
	_, home := newRemotes(t, nil)
	var restarted []string
	m := remote.New(remote.Config{Home: home, Self: "/usr/local/bin/hauth",
		Stream: func(context.Context, io.Writer, string, string, ...string) error { return nil },
		Runner: func(_ context.Context, _ string, args ...string) (string, string, int, error) {
			if slices.Contains(args, "restart") {
				restarted = append(restarted, args[len(args)-1])
			}
			var show strings.Builder
			for _, arg := range args {
				if strings.HasSuffix(arg, ".service") {
					fmt.Fprintf(&show, "Id=%s\nActiveState=active\nSubState=running\n\n", arg)
				}
			}
			return show.String(), "", 0, nil
		},
	})
	for dir, place := range map[string]string{"shop": remote.PlaceHost, "blog": remote.PlaceContainer} {
		if _, err := m.Add(t.Context(), remote.Spec{Harness: "claude", Dir: dir, Place: place}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := adapter.Get("claude"); !ok {
		adapter.Register(claude.New(common.Config{Home: home, StateDir: t.TempDir()}))
	}
	a := newApp(t, Config{Home: home, StateDir: t.TempDir(), Logf: t.Logf, Remotes: m})
	restarted = nil
	if err := a.logout(t.Context(), "claude", func() {}); err != nil || len(restarted) != 0 {
		t.Errorf("signing in again interrupts %q, %v", restarted, err)
	}
	if err := a.Logout(t.Context(), "claude"); err != nil || len(restarted) != 1 || !strings.Contains(restarted[0], "shop") {
		t.Errorf("the server's account ended, restarted %q, %v", restarted, err)
	}
}
