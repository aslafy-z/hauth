package lease_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/lease"
	"github.com/aslafy-z/hauth/internal/store"
	"github.com/aslafy-z/hauth/internal/store/file"
)

func TestEnsureHolderAndShouldPush(t *testing.T) {
	st := file.New(t.TempDir())
	ctx := context.Background()
	a := lease.NewManager(st, "alice", "wsA", time.Second)
	b := lease.NewManager(st, "alice", "wsB", time.Second)

	held, holder, err := a.EnsureHolder(ctx, "claude")
	if err != nil || !held || holder != "wsA" {
		t.Fatalf("A EnsureHolder: %v %q %v", held, holder, err)
	}
	held, holder, err = b.EnsureHolder(ctx, "claude")
	if err != nil || held || holder != "wsA" {
		t.Fatalf("B EnsureHolder while A holds: %v %q %v", held, holder, err)
	}

	if ok, _ := b.ShouldPush(ctx, "claude", adapter.RefreshRotating); ok {
		t.Fatal("rotating: non-holder must not push")
	}
	if ok, _ := b.ShouldPush(ctx, "claude", adapter.RefreshStable); !ok {
		t.Fatal("stable: everyone may push")
	}
	if ok, _ := b.ShouldPush(ctx, "claude", adapter.RefreshNone); ok {
		t.Fatal("none: nothing to push")
	}
}

func TestRunRenewalReleasesOnCancel(t *testing.T) {
	st := file.New(t.TempDir())
	ctx := context.Background()
	ttl := 300 * time.Millisecond
	a := lease.NewManager(st, "alice", "wsA", ttl)
	b := lease.NewManager(st, "alice", "wsB", ttl)

	if held, _, _ := a.EnsureHolder(ctx, "codex"); !held {
		t.Fatal("A should hold")
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		a.RunRenewal(rctx, "codex")
		close(done)
	}()
	// The renewal loop keeps the lease alive past its own TTL.
	time.Sleep(ttl + ttl/2)
	if held, holder, _ := b.EnsureHolder(ctx, "codex"); held {
		t.Fatalf("B acquired while A renews (holder %q)", holder)
	}
	cancel()
	<-done
	// Release on shutdown means B does not have to wait for expiry.
	if held, _, _ := b.EnsureHolder(ctx, "codex"); !held {
		t.Fatal("B could not acquire after A released")
	}
}

// flaky is a store that fails for a while, as shared storage can.
type flaky struct {
	store.Store
	down atomic.Bool
}

func (f *flaky) Renew(ctx context.Context, user, harness, instance string, ttl time.Duration) (store.Lease, error) {
	if f.down.Load() {
		return store.Lease{}, errors.New("input/output error")
	}
	return f.Store.Renew(ctx, user, harness, instance, ttl)
}

func TestRenewalSurvivesAnError(t *testing.T) {
	st := &flaky{Store: file.New(t.TempDir())}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const ttl = 600 * time.Millisecond
	a := lease.NewManager(st, "alice", "wsA", ttl)
	if held, _, _ := a.EnsureHolder(ctx, "codex"); !held {
		t.Fatal("A should hold")
	}
	st.down.Store(true)
	go a.RunRenewal(ctx, "codex")
	time.Sleep(ttl / 2)
	st.down.Store(false)
	time.Sleep(ttl)
	if held, _, _ := lease.NewManager(st, "alice", "wsB", ttl).EnsureHolder(ctx, "codex"); held {
		t.Error("one error ended the renewal")
	}
}
