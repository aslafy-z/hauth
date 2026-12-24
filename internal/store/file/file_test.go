package file

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/store"
)

func testBundle(t *testing.T, harness, content string) bundle.Bundle {
	t.Helper()
	rel := ".config/" + harness + "/creds.json"
	b, err := bundle.Build(harness, "ws-test", map[string][]byte{rel: []byte(content)}, []string{rel})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPutGetRoundtrip(t *testing.T) {
	s := New(t.TempDir())
	ctx := context.Background()
	b := testBundle(t, "gh", "tok-v1")

	if _, _, err := s.Get(ctx, "alice", "gh"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get on empty store: want ErrNotFound, got %v", err)
	}
	rev, err := s.Put(ctx, "alice", "gh", b, "")
	if err != nil {
		t.Fatal(err)
	}
	if rev != "1" {
		t.Fatalf("first rev: want 1, got %s", rev)
	}
	got, gotRev, err := s.Get(ctx, "alice", "gh")
	if err != nil {
		t.Fatal(err)
	}
	if gotRev != "1" || got.Manifest.Harness != "gh" || len(got.Data) == 0 {
		t.Fatalf("roundtrip mismatch: rev=%s manifest=%+v", gotRev, got.Manifest)
	}
}

func TestPutCAS(t *testing.T) {
	s := New(t.TempDir())
	ctx := context.Background()
	b := testBundle(t, "gh", "tok-v1")

	if _, err := s.Put(ctx, "alice", "gh", b, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, "alice", "gh", b, ""); !errors.Is(err, store.ErrCASConflict) {
		t.Fatalf("Put with empty expectRev on existing entry: want conflict, got %v", err)
	}
	if _, err := s.Put(ctx, "alice", "gh", b, "999"); !errors.Is(err, store.ErrCASConflict) {
		t.Fatalf("Put with stale expectRev: want conflict, got %v", err)
	}
	rev, err := s.Put(ctx, "alice", "gh", b, "1")
	if err != nil || rev != "2" {
		t.Fatalf("Put with matching rev: got rev=%s err=%v", rev, err)
	}
}

func TestListAndDelete(t *testing.T) {
	s := New(t.TempDir())
	ctx := context.Background()

	if entries, err := s.List(ctx, "alice"); err != nil || len(entries) != 0 {
		t.Fatalf("list on empty store: %v %v", entries, err)
	}
	if _, err := s.Put(ctx, "alice", "gh", testBundle(t, "gh", "a"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, "alice", "codex", testBundle(t, "codex", "b"), ""); err != nil {
		t.Fatal(err)
	}
	entries, err := s.List(ctx, "alice")
	if err != nil || len(entries) != 2 {
		t.Fatalf("list: want 2 entries, got %v %v", entries, err)
	}
	for _, e := range entries {
		if e.Instance != "ws-test" || e.Rev != "1" {
			t.Fatalf("entry metadata: %+v", e)
		}
	}
	if err := s.Delete(ctx, "alice", "gh", store.AnyRev, bundle.Manifest{Past: map[string][]string{"": {"x"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Get(ctx, "alice", "gh"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get after delete: want ErrNotFound, got %v", err)
	}
	if entries, _ := s.List(ctx, "alice"); len(entries) != 1 {
		t.Fatalf("list after delete: want 1 entry, got %v", entries)
	}
	for _, name := range []string{"gh", "never-stored"} {
		if err := s.Delete(ctx, "alice", name, store.AnyRev, bundle.Manifest{}); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("deleting %s, which is not there: want ErrNotFound, got %v", name, err)
		}
	}
}

// Another process may hang with the lock: whoever waits gives up in time.
func TestLockGivesUp(t *testing.T) {
	s := New(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := s.withLock(ctx, s.harnessDir("alice", "gh"), func() error {
		_, _, err := New(s.root).Get(ctx, "alice", "gh")
		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}
	if _, _, err := s.Get(context.Background(), "alice", "gh"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the lock stays: %v", err)
	}
}

// A revision is never given twice: whoever read the entry before a Delete cannot
// write over the one after it.
func TestRevisionsAfterADelete(t *testing.T) {
	s := New(t.TempDir())
	ctx := context.Background()
	before, err := s.Put(ctx, "alice", "gh", testBundle(t, "gh", "a"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "alice", "gh", store.AnyRev, bundle.Manifest{Past: map[string][]string{"": {"x"}}}); err != nil {
		t.Fatal(err)
	}
	b, rev, err := s.Get(ctx, "alice", "gh")
	if !errors.Is(err, store.ErrDeleted) || rev != "" || len(b.Manifest.Past) != 1 {
		t.Errorf("after a delete: %+v, rev %q, %v", b.Manifest, rev, err)
	}
	if err := s.Delete(ctx, "alice", "gh", store.AnyRev, bundle.Manifest{}); !errors.Is(err, store.ErrNotFound) {
		t.Error(err)
	}
	if b, _, _ := s.Get(ctx, "alice", "gh"); len(b.Manifest.Past) != 1 {
		t.Error("a second delete forgets what the first one kept")
	}
	if _, err := s.Put(ctx, "alice", "gh", testBundle(t, "gh", "b"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, "alice", "gh", testBundle(t, "gh", "a"), before); !errors.Is(err, store.ErrCASConflict) {
		t.Errorf("a write over what came after the delete: %v", err)
	}
}

// What cannot be read is not taken for an empty store, which others would fill.
func TestUnreadable(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{revFile, deletedFile} {
		s := New(t.TempDir())
		if _, err := s.Put(ctx, "alice", "gh", testBundle(t, "gh", "a"), ""); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(s.harnessDir("alice", "gh"), name)
		if err := errors.Join(os.RemoveAll(filepath.Join(s.harnessDir("alice", "gh"), revFile)), os.Mkdir(path, 0o700)); err != nil {
			t.Fatal(err)
		}
		_, _, got := s.Get(ctx, "alice", "gh")
		_, put := s.Put(ctx, "alice", "gh", testBundle(t, "gh", "b"), "")
		for call, err := range map[string]error{"get": got, "put": put} {
			if err == nil || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrCASConflict) {
				t.Errorf("%s with an unreadable %s: %v", call, name, err)
			}
		}
		if name == deletedFile {
			continue
		}
		if _, err := s.List(ctx, "alice"); err == nil {
			t.Error("list says nothing")
		}
		if err := s.Delete(ctx, "alice", "gh", store.AnyRev, bundle.Manifest{}); err == nil || errors.Is(err, store.ErrNotFound) {
			t.Errorf("delete: %v", err)
		}
	}
}

func TestShared(t *testing.T) {
	home := t.TempDir()
	if Shared(filepath.Join(home, ".local", "share", "hauth", "store"), home) {
		t.Error("a store in the home, not there yet, is not shared")
	}
	other, err := os.MkdirTemp("/dev/shm", "hauth")
	if err != nil {
		t.Skip("no second disk here")
	}
	defer os.RemoveAll(other)
	a, _ := disk(home)
	if b, _ := disk(other); a == b {
		t.Skip("no second disk here")
	}
	if !Shared(filepath.Join(other, "store"), home) {
		t.Error("a store on another disk is shared")
	}
}
