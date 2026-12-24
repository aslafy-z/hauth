package remote

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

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
