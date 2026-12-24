package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestFindSession(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", "")
	findSession(root)
	if got := os.Getenv("XDG_RUNTIME_DIR"); got != "" {
		t.Errorf("no session, got %q", got)
	}
	dir := filepath.Join(root, strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	findSession(root)
	if got := os.Getenv("XDG_RUNTIME_DIR"); got != dir {
		t.Errorf("got %q", got)
	}
	t.Setenv("XDG_RUNTIME_DIR", "/kept")
	if findSession(root); os.Getenv("XDG_RUNTIME_DIR") != "/kept" {
		t.Error("the session's own value was replaced")
	}
}

// cloud-init runs commands without HOME.
func TestSetupWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("PATH", os.Getenv("PATH")) // setup changes it
	e, err := setup(&rootFlags{user: "agent", storeKind: "none"}, nil)
	if err != nil || e.home == "" {
		t.Errorf("home %+v, %v", e, err)
	}
}

func TestOpensWithoutKey(t *testing.T) {
	code := http.StatusOK
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
	listen := ts.Listener.Addr().String()
	if !opensWithoutKey(t.Context(), listen) {
		t.Error("an open page went unnoticed")
	}
	code = http.StatusUnauthorized
	if opensWithoutKey(t.Context(), listen) {
		t.Error("a page that asks for the key counts as open")
	}
	ts.Close()
	if opensWithoutKey(t.Context(), listen) {
		t.Error("nothing listens there")
	}
}
