package remote

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Unkept reports whether the home directory is part of a container, and is
// deleted with it: somebody has forgotten the volume.
func (m *Manager) Unkept() bool {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	home, err2 := filepath.EvalSymlinks(m.cfg.Home)
	return err == nil && err2 == nil && inContainer() && !onVolume(string(mounts), home)
}

// OnVolume reports whether a folder outlives the container.
func OnVolume(dir string) bool {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	return err == nil && onVolume(string(mounts), dir)
}

// onOwnMount reports whether what a folder is mounted with belongs to this
// user: hauth's volume, and not a folder of the machine.
func onOwnMount(dir string) bool {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	at, _ := mountOf(string(mounts), dir)
	var st unix.Stat_t
	return unix.Stat(at, &st) == nil && int(st.Uid) == os.Getuid()
}

func inContainer() bool {
	for _, mark := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(mark); err == nil {
			return true
		}
	}
	var fs unix.Statfs_t
	return unix.Statfs("/", &fs) == nil && fs.Type == unix.OVERLAYFS_SUPER_MAGIC
}

// onVolume reports whether a folder is on something mounted in the container,
// other than memory. The disk alone does not tell: a volume may be a folder of
// the one that holds the container. See proc_pid_mountinfo(5).
func onVolume(mounts, dir string) bool {
	at, kind := mountOf(mounts, dir)
	return at != "/" && kind != "tmpfs"
}

// mountOf finds where what holds a folder is mounted, and its file system.
func mountOf(mounts, dir string) (at, kind string) {
	at = "/"
	for line := range strings.Lines(mounts) {
		mount, source, _ := strings.Cut(line, " - ")
		f, src := strings.Fields(mount), strings.Fields(source)
		if len(f) < 5 || len(src) == 0 {
			continue
		}
		point := unescape(f[4])
		if len(point) >= len(at) && (point == dir || strings.HasPrefix(dir, strings.TrimSuffix(point, "/")+"/")) {
			at, kind = point, src[0]
		}
	}
	return at, kind
}

// unescape reads a path where a space is \040.
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
