package session

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
)

func run(t *testing.T, script string) (*Session, time.Duration) {
	t.Helper()
	began := time.Now()
	s, err := Start(context.Background(), "x", adapter.Method{ID: "create", Argv: []string{"sh", "-c", script}}, Options{Home: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("it never ends")
	}
	return s, time.Since(began)
}

// What a command says right before it ends is often why it failed.
func TestLastWordsAreRead(t *testing.T) {
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			for i := range 100 {
				if s, _ := run(t, "echo error: no network; exit 1"); !strings.Contains(string(s.Ring()), "no network") {
					t.Errorf("lost at try %d: %q", i, s.Ring())
					return
				}
			}
		})
	}
	all.Wait()
}

// A program left behind holds the terminal, not the session.
func TestLeftBehind(t *testing.T) {
	s, took := run(t, "trap '' HUP; sleep 15 & echo started")
	if !strings.Contains(string(s.Ring()), "started") || took > 10*time.Second {
		t.Errorf("%q after %s", s.Ring(), took)
	}
}
