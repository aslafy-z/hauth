package main

import (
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
