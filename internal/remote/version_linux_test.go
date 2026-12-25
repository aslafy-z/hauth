package remote

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClaudeIsGone(t *testing.T) {
	m, home := newContainer(t, "")
	supervise(t, m)
	id, err := m.Add(t.Context(), Spec{Harness: "claude", Dir: "shop"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	bin := filepath.Join(home, ".local", "bin", "claude")
	for what, change := range map[string]func() error{
		"cut short by a power cut": func() error { return os.WriteFile(bin, nil, 0o755) },
		"missing":                  func() error { return os.RemoveAll(bin) },
	} {
		if err := errors.Join(change(), m.Restart(t.Context(), id)); err != nil {
			t.Fatal(err)
		}
		eventually(t, what, func() bool { r := only(t, m); return r.NeedsCLI && strings.Contains(r.Why, "hauth install claude") })
		if am, err := m.Update(id); err != nil || !slices.Equal(am.Argv[1:], []string{"install", "claude"}) {
			t.Errorf("%s: an update runs %q, %v", what, am.Argv, err)
		}
		if known, err := m.CatchUp(t.Context(), id); err != nil || !known {
			t.Errorf("%s: restarted, yet %v, %v", what, known, err)
		}
	}
}

// Connecting a phone runs a second server, which can end before the agent's.
func TestConnectLeavesTheVersionInUse(t *testing.T) {
	m, home := newContainer(t, "")
	t.Setenv("HOME", home)
	t.Setenv("PATH", filepath.Join(home, ".local", "bin")+":/usr/bin:/bin")
	writeUnder(t, "#!/bin/sh\n", home, ".local", "bin", "podman")
	m.cfg.Install = func(context.Context, string, func(string, ...any)) error { return errors.New("no network") }
	bin := filepath.Join(mkdir(t, home, ".local/share/claude/versions"), "2.1.1")
	link := filepath.Join(home, ".local/bin/claude")
	if err := errors.Join(os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755), os.Remove(link), os.Symlink(bin, link)); err != nil {
		t.Fatal(err)
	}
	s := Spec{Harness: "claude", Name: "shop", Dir: mkdir(t, home, "shop"), Place: PlaceContainer, Access: AccessAsk}
	release, err := holdVersion(home, s.ID(), bin, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	held := func(as ServeAs) int {
		t.Helper()
		if err := m.Serve(t.Context(), s, as, io.Discard, t.Logf); err != nil {
			t.Fatal(err)
		}
		entries, _ := os.ReadDir(claudeInUse(home, s.ID()))
		return len(entries)
	}
	if n := held(ServeAs{Beside: true}); n != 1 {
		t.Errorf("a second server leaves %d", n)
	}
	if n := held(ServeAs{}); n != 0 {
		t.Errorf("the agent's own server leaves %d", n)
	}
	unit, err := m.render(s)
	if err != nil {
		t.Fatal(err)
	}
	mkdir(t, m.unitDir())
	for _, place := range []string{PlaceContainer, PlaceFence} {
		if err := os.WriteFile(filepath.Join(m.unitDir(), unitName(s.ID())), []byte(strings.Replace(unit, "Place="+PlaceContainer, "Place="+place, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if am, err := m.Connect(s.ID()); err != nil || !slices.Contains(am.Argv, "--beside") {
			t.Errorf("%s: %q, %v", place, am.Argv, err)
		}
	}
}

func TestUpdate(t *testing.T) {
	m, home := newContainer(t, "")
	versions := filepath.Join(home, ".local/share/claude/versions")
	mkdir(t, versions)
	link := filepath.Join(home, ".local/bin/claude")
	// The update puts a new version in place once, then finds nothing.
	starts := filepath.Join(t.TempDir(), "starts")
	script := "#!/bin/sh\ncd " + versions + `
if [ "$1" != update ]; then echo >>` + starts + `; exec sleep 60; fi
[ -e 2.1.2 ] || { cp 2.1.1 2.1.2; ln -sfn "$PWD/2.1.2" ` + link + "; }\n"
	if err := os.WriteFile(filepath.Join(versions, "2.1.1"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	relink := func(to string) {
		t.Helper()
		_ = os.Remove(link)
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	relink(filepath.Join(versions, "2.1.1"))
	supervise(t, m)
	ctx := context.Background()
	id, err := m.Add(ctx, Spec{Harness: "claude", Dir: "shop"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// Its time is settled once the program runs: "running" is also said before.
	started := func(times int) bool {
		data, _ := os.ReadFile(starts)
		return len(data) == times
	}
	eventually(t, "it runs", func() bool { return started(1) })
	before := only(t, m)
	if before.State != StateRunning || before.Version != "2.1.1" || before.Behind {
		t.Fatalf("just started: %s, %q, behind %v", before.State, before.Version, before.Behind)
	}

	update := func() {
		t.Helper()
		am, err := m.Update(id)
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(am.Argv[0], am.Argv[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	// Seconds are what systemd counts in, and the clock of files is a bit late.
	time.Sleep(time.Until(before.Since.Truncate(time.Second).Add(1100 * time.Millisecond)))
	update()
	if r := only(t, m); r.Version != "2.1.2" || !r.Behind {
		t.Fatalf("updated: %q, behind %v", r.Version, r.Behind)
	}
	if known, err := m.CatchUp(ctx, id); err != nil || !known {
		t.Fatal(known, err)
	}
	eventually(t, "it starts again", func() bool { return started(2) })
	now := only(t, m).Since
	if r := only(t, m); r.State != StateRunning || r.Behind {
		t.Errorf("started again: %s, behind %v", r.State, r.Behind)
	}

	update()
	if known, err := m.CatchUp(ctx, id); err != nil || !known {
		t.Fatal(known, err)
	}
	if r := only(t, m); !r.Since.Equal(now) {
		t.Error("restarted for nothing")
	}

	relink(filepath.Join(versions, "<b>2.1.3"))
	if r := only(t, m); r.Version != "" {
		t.Errorf("version %q", r.Version)
	}
}
