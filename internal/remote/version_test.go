package remote

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHoldVersion(t *testing.T) {
	home := t.TempDir()
	versions := filepath.Join(home, ".local/share/claude/versions")
	mkdir(t, versions)
	mkdir(t, home, ".local/bin")
	bin, file := filepath.Join(home, ".local/bin/claude"), filepath.Join(versions, "2.1.1")
	if err := os.WriteFile(file, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, bin); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(home, ".cache/hauth/claude-in-use")
	mkdir(t, kept)
	if err := os.WriteFile(filepath.Join(kept, "2.1.0"), nil, 0o755); err != nil { // of a server that was killed
		t.Fatal(err)
	}
	hold := func() func() {
		t.Helper()
		release, err := holdVersion(home, bin, 5*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	names := func() (names []string) {
		entries, _ := os.ReadDir(kept)
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	comesBack := func() {
		t.Helper()
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		for range 400 {
			if got, _ := os.ReadFile(file); string(got) == "v1" {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("the version in use stays deleted")
	}

	first, second := hold(), hold()
	if got := names(); len(got) != 1 || got[0] != "2.1.1" {
		t.Fatalf("kept %q", got)
	}
	comesBack()
	first()
	comesBack() // the second still runs it
	second()
	if got := names(); got != nil {
		t.Errorf("kept %q for nobody", got)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := os.Stat(file); err == nil {
		t.Error("a version that nobody runs comes back")
	}

	other := filepath.Join(home, "claude")
	if err := os.WriteFile(other, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if release, err := holdVersion(home, other, time.Hour); err != nil || names() != nil {
		t.Errorf("a Claude installed another way: %v, %q", err, names())
	} else {
		release()
	}
}
