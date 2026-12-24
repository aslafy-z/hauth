package remote

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
)

// An agent can write the name that it is read from.
var versionPattern = regexp.MustCompile(`^\d{1,6}(\.\d{1,6}){1,3}$`)

// claudeVersion is the Claude that an agent gets at its next start, and since
// when, or nothing where another installer than Claude's own put it there.
func (m *Manager) claudeVersion(s Spec) (version string, since time.Time) {
	home := m.cfg.Home
	if s.apart() {
		home = m.sandboxHome()
	}
	link := filepath.Join(home, ".local", "bin", "claude")
	file, err := os.Readlink(link)
	if err != nil || !versionPattern.MatchString(filepath.Base(file)) {
		return "", time.Time{}
	}
	version = filepath.Base(file)
	// The first agent installs Claude after its own start. That is no update:
	// an update leaves the version before it in place.
	others, _ := os.ReadDir(filepath.Join(home, ".local", "share", "claude", "versions"))
	if info, err := os.Lstat(link); err == nil && len(others) > 1 {
		since = info.ModTime().Truncate(time.Second) // as systemd tells time
	}
	return version, since
}

// Update returns Claude's own update, run where an agent finds its Claude. All
// agents that see only their project share one.
func (m *Manager) Update(id string) (adapter.Method, error) {
	s, err := m.known(id)
	if err != nil {
		return adapter.Method{}, err
	}
	if s.Harness != "claude" {
		return adapter.Method{}, fmt.Errorf("hauth cannot update %s", s.Harness)
	}
	am := adapter.Method{ID: "update", Title: "Update Claude", Timeout: 10 * time.Minute}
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

// CatchUp restarts an agent that runs an older Claude than the installed one.
func (m *Manager) CatchUp(ctx context.Context, id string) error {
	remotes, err := m.List(ctx)
	if err != nil {
		return err
	}
	for _, r := range remotes {
		if r.ID == id && r.Behind {
			return m.restart(ctx, id, false)
		}
	}
	return nil
}

// holdVersion keeps the file of the Claude that runs in place, until release.
//
// Claude starts each conversation from the file of its server, and an update
// deletes the old versions that no process uses. It only finds the processes of
// its own container, while all sandboxes share the folder.
func holdVersion(home, bin string, every time.Duration) (release func(), err error) {
	file, err := filepath.EvalSymlinks(bin)
	if err != nil || filepath.Dir(file) != filepath.Join(home, ".local", "share", "claude", "versions") {
		return func() {}, err // not one that Claude deletes
	}
	f, err := os.Open(file)
	if err != nil {
		return func() {}, err
	}
	// The lock is on what the links lead to, so it covers the one kept here
	// for all who run this version, and goes away with the last of them.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		return func() {}, errors.Join(err, f.Close())
	}
	dir := filepath.Join(home, ".cache", "hauth", "claude-in-use")
	done := make(chan struct{})
	release = func() {
		close(done)
		_ = f.Close()
		dropUnused(dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return release, err
	}
	dropUnused(dir)
	kept := filepath.Join(dir, filepath.Base(file))
	if err := os.Link(file, kept); err != nil && !errors.Is(err, fs.ErrExist) {
		return release, err
	}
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
	return release, nil
}

// dropUnused removes the versions that nobody runs any more, also those of
// servers that were killed.
func dropUnused(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			_ = os.Remove(f.Name())
		}
		_ = f.Close()
	}
}
