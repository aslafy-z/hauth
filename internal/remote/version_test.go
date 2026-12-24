package remote

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBehind(t *testing.T) {
	m, _, home := newTest(t)
	in := mkdir(t, home, ".local/share/hauth/sandbox")
	mkdir(t, in, ".local/bin")
	versions := mkdir(t, in, ".local/share/claude/versions")
	mkdir(t, versions, "2.1.1")
	if err := os.Symlink(filepath.Join(versions, "2.1.1"), filepath.Join(in, ".local/bin/claude")); err != nil {
		t.Fatal(err)
	}
	s := Spec{Harness: "claude", Dir: "/srv/shop", Place: PlaceContainer}
	check := func(what string, started time.Time, want bool) {
		t.Helper()
		if v, behind := m.claudeOf(s, started); v != "2.1.1" || behind != want {
			t.Errorf("%s: %q, behind %v", what, v, behind)
		}
	}
	before, after := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	check("it installed Claude after its own start", before, false)
	mkdir(t, versions, "2.1.0")
	check("updated since its start", before, true)
	check("started since the update", after, false)
	held := mkdir(t, claudeInUse(in, s.ID()), "2.1.1")
	check("updated while it started, and runs the new one", before, false)
	if err := os.Rename(held, filepath.Join(filepath.Dir(held), "2.1.0")); err != nil {
		t.Fatal(err)
	}
	check("runs the old one", after, true)
}

func TestHoldVersion(t *testing.T) {
	real := t.TempDir()
	home := filepath.Join(t.TempDir(), "home") // as where /home is a link
	if err := os.Symlink(real, home); err != nil {
		t.Fatal(err)
	}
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
	leftover := mkdir(t, claudeInUse(home, "a"))
	if err := os.WriteFile(filepath.Join(leftover, "2.1.0"), nil, 0o755); err != nil { // of a server that was killed
		t.Fatal(err)
	}
	hold := func(id string) func() {
		t.Helper()
		release, err := holdVersion(home, id, bin, 5*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	names := func(id string) (names []string) {
		entries, _ := os.ReadDir(claudeInUse(home, id))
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

	first, second := hold("a"), hold("b")
	if got := names("a"); len(got) != 1 || got[0] != "2.1.1" {
		t.Fatalf("kept %q", got)
	}
	comesBack()
	first()
	comesBack() // the second still runs it
	second()
	if a, b := names("a"), names("b"); a != nil || b != nil {
		t.Errorf("kept %q and %q for nobody", a, b)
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
	if release, err := holdVersion(home, "a", other, time.Hour); err != nil || names("a") != nil {
		t.Errorf("a Claude installed another way: %v, %q", err, names("a"))
	} else {
		release()
	}
}

// Any agent can write the folder that all of them share.
func TestHoldVersionStaysInItsFolder(t *testing.T) {
	home := t.TempDir()
	versions := mkdir(t, home, ".local/share/claude/versions")
	bin := filepath.Join(versions, "2.1.1")
	project := mkdir(t, home, "shop")
	for _, path := range []string{bin, filepath.Join(project, "2.1.0"), filepath.Join(project, "README.md")} {
		if err := os.WriteFile(path, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mkdir(t, claudeInUse(home, ""))
	if err := os.Symlink(project, claudeInUse(home, "shop")); err != nil {
		t.Fatal(err)
	}
	release, err := holdVersion(home, "shop", bin, time.Hour)
	if err == nil {
		t.Error("kept in the project")
	}
	release()
	if left, _ := os.ReadDir(project); len(left) != 2 {
		t.Errorf("left %v", left)
	}
}
