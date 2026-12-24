package remote

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
)

// An agent can write the name that it is read from.
var versionPattern = regexp.MustCompile(`^\d{1,6}(\.\d{1,6}){1,3}$`)

// claudeOf is the Claude that an agent gets at its next start, and whether it
// still runs another one. Without a version, another installer than Claude's
// own put it there.
func (m *Manager) claudeOf(s Spec, started time.Time) (version string, behind bool) {
	home := m.cfg.Home
	if s.apart() {
		home = m.sandboxHome()
	}
	link := filepath.Join(home, ".local", "bin", "claude")
	file, err := os.Readlink(link)
	if err != nil || !versionPattern.MatchString(filepath.Base(file)) {
		return "", false
	}
	version = filepath.Base(file)
	if s.apart() {
		if held, _ := os.ReadDir(claudeInUse(home, s.ID())); len(held) == 1 {
			return version, held[0].Name() != version
		}
		// The first agent installs Claude after its own start. That is no
		// update: an update leaves the version before it in place.
		if all, _ := os.ReadDir(filepath.Join(home, ".local", "share", "claude", "versions")); len(all) < 2 {
			return version, false
		}
	}
	info, err := os.Lstat(link)
	return version, err == nil && info.ModTime().Truncate(time.Second).After(started) // systemd counts in seconds
}

// Update returns Claude's own update, run where an agent finds its Claude. All
// agents that see only their project share one. A CLI that is missing or
// damaged is installed.
func (m *Manager) Update(id string) (adapter.Method, error) {
	s, err := m.known(id)
	if err != nil {
		return adapter.Method{}, err
	}
	am := adapter.Method{ID: "update", Title: "Update " + s.Harness, Timeout: 10 * time.Minute}
	if s.Place == PlaceHost && m.missing(s.Harness) {
		am.Argv = []string{m.cfg.Self, "install", s.Harness}
		return am, nil
	}
	if s.Harness != "claude" {
		return adapter.Method{}, fmt.Errorf("hauth cannot update %s", s.Harness)
	}
	switch {
	case s.Place == PlaceKubernetes:
		return adapter.Method{}, errors.New("run `claude update` in a terminal of this agent, then restart it")
	case s.Place == PlaceFence:
		return m.fenceMethod(am, id, "claude", "update"), nil
	case s.apart():
		am.Argv = m.runArgs(s, "claude", "update")
		return am, nil
	}
	bin, err := m.lookPath(s.Harness)
	am.Argv = []string{bin, "update"}
	return am, err
}

// CatchUp restarts an agent that runs an older Claude than the installed one,
// or that could not run. It reports false when it did not, and nothing tells
// the versions.
func (m *Manager) CatchUp(ctx context.Context, id string) (known bool, err error) {
	remotes, err := m.List(ctx)
	if err != nil {
		return false, err
	}
	for _, r := range remotes {
		if r.ID == id {
			if r.Behind || r.State == StateRetrying || r.State == StateFailed {
				return true, m.restart(ctx, id, false)
			}
			return r.Version != "", nil
		}
	}
	return false, nil
}

// claudeInUse is where an agent that sees only its project keeps the file of
// the Claude it runs, under its version, in the home that these agents share.
func claudeInUse(home, id string) string {
	return filepath.Join(home, ".cache", "hauth", "claude-in-use", id)
}

// holdVersion keeps the file of the Claude that agent id runs in place, until
// release.
//
// Claude starts each conversation from the file of its server, and an update
// deletes the old versions that no process uses. It only finds the processes of
// its own container, while all sandboxes share the folder.
func holdVersion(home, id, bin string, every time.Duration) (release func(), err error) {
	release = func() {}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return release, err
	}
	file, err := filepath.EvalSymlinks(bin)
	if err != nil || filepath.Dir(file) != filepath.Join(home, ".local", "share", "claude", "versions") {
		return release, err // not one that Claude deletes
	}
	dir := claudeInUse(home, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return release, err
	}
	if err := letGo(dir); err != nil { // of a server that was killed
		return release, err
	}
	kept := filepath.Join(dir, filepath.Base(file))
	if err := os.Link(file, kept); err != nil {
		return release, err
	}
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
					_ = os.Link(kept, file)
				}
			}
		}
	}()
	return func() {
		close(done)
		_ = letGo(dir)
	}, nil
}

// letGo empties a folder of claudeInUse. Another agent can have put a link in
// its way, to where only this one may delete.
func letGo(dir string) error {
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return errors.Join(fmt.Errorf("%s is not the folder it was", dir), err)
	}
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		if versionPattern.MatchString(e.Name()) {
			err = errors.Join(err, os.Remove(filepath.Join(dir, e.Name())))
		}
	}
	return err
}
