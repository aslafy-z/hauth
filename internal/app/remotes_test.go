package app

import (
	"context"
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
