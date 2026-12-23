package app

import (
	"context"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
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
