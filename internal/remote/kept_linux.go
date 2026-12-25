package remote

import (
	"os"

	"golang.org/x/sys/unix"
)

// Unkept reports whether the home directory is part of a container, and is
// deleted with it: somebody has forgotten the volume.
func (m *Manager) Unkept() bool { return inContainer() && sameDisk("/", m.cfg.Home) }

func inContainer() bool {
	for _, mark := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(mark); err == nil {
			return true
		}
	}
	var fs unix.Statfs_t
	return unix.Statfs("/", &fs) == nil && fs.Type == unix.OVERLAYFS_SUPER_MAGIC
}

func sameDisk(a, b string) bool {
	var x, y unix.Stat_t
	return unix.Stat(a, &x) == nil && unix.Stat(b, &y) == nil && x.Dev == y.Dev
}
