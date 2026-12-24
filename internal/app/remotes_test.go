package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/fake"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/session"
)

// Opening a terminal must not interrupt the preparation of the same agent.
func TestPreparationIsNotReplaced(t *testing.T) {
	a := New(Config{Home: t.TempDir(), StateDir: t.TempDir()})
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
	a := New(Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf, Remotes: remote.New(remote.Config{Home: t.TempDir()})})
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

func TestOnlyAFailedSetupRunsAgain(t *testing.T) {
	a := New(Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf, Remotes: remote.New(remote.Config{Home: t.TempDir()})})
	if _, err := a.RemoteSession(t.Context(), "claude-x", "retry", remote.SignIn{}); err == nil {
		t.Error("nothing was set up")
	}
	count := filepath.Join(t.TempDir(), "runs")
	m := adapter.Method{ID: "create", Argv: []string{"sh", "-c", "echo run >>" + count + "; echo error: no network; exit 1"}}
	for range 2 {
		id, err := a.startTool(t.Context(), "claude-x", m, nil)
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
}

func TestNothingEndsAnUpdate(t *testing.T) {
	a := New(Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf})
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
	a := New(Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf})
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
		a := New(Config{Home: t.TempDir(), StateDir: t.TempDir(), Logf: t.Logf})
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
	a := New(Config{Home: t.TempDir(), StateDir: t.TempDir()})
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
