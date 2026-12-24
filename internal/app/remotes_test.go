package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/remote"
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
