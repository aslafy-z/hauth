package remote

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// See landlock(7). Each version of its interface adds something to close.
const (
	fenceABI   = 6 // Linux 6.12: signals and abstract sockets
	socketsABI = 9 // Linux 7.1: sockets with a path

	accessResolveUnix = 1 << 16 // LANDLOCK_ACCESS_FS_RESOLVE_UNIX
	accessAll         = 1<<16 - 1
	accessRead        = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	accessDevice      = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	// accessFile are the rights that mean something on a file.
	accessFile = accessDevice | unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_TRUNCATE
)

// landlockABI is the version the kernel has, or 0.
var landlockABI = sync.OnceValue(func() int {
	v, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0
	}
	return int(v)
})

func writable(path string) bool { return unix.Access(path, unix.W_OK) == nil }

// Where programs, their settings and what they ask the kernel are. /run, /var
// and /tmp are left out: other programs keep sockets and secrets there. So is
// /dev/pts, which has the terminals of others.
var (
	systemDirs = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/etc", "/opt", "/nix", "/proc", "/sys", "/etc/resolv.conf"}
	devices    = []string{"/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom", "/dev/tty"}
)

// confine becomes bin, which can change only what is in whole and read only
// that, read and the system. It holds for everything that bin starts, and
// nothing can undo it. It also ends sudo.
func confine(whole, read []string, bin string, argv, env []string) error {
	// The fence is around this thread, which is the one that becomes bin.
	runtime.LockOSThread()
	rules := unix.LandlockRulesetAttr{
		Access_fs: accessAll,
		Scoped:    unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET | unix.LANDLOCK_SCOPE_SIGNAL,
	}
	if landlockABI() >= socketsABI {
		rules.Access_fs |= accessResolveUnix
	}
	r, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&rules)), unsafe.Sizeof(rules), 0)
	if errno != 0 {
		return fmt.Errorf("landlock: %w", errno)
	}
	allow := func(path string, access uint64) error {
		fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		defer func() { _ = unix.Close(fd) }()
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			access &= accessFile
		}
		rule := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
		if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, r, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); errno != 0 {
			return fmt.Errorf("landlock %s: %w", path, errno)
		}
		return nil
	}
	var errs []error
	for _, path := range whole {
		errs = append(errs, allow(path, accessAll))
	}
	for _, path := range slices.Concat(systemDirs, read) {
		errs = append(errs, allow(path, accessRead))
	}
	for _, path := range devices {
		errs = append(errs, allow(path, accessDevice))
	}
	// Shared memory goes by names that nobody can guess: they are not listed.
	errs = append(errs, allow("/dev/shm", accessAll&^unix.LANDLOCK_ACCESS_FS_READ_DIR))
	if tty, err := os.Readlink("/proc/self/fd/0"); err == nil && strings.HasPrefix(tty, "/dev/pts/") && filepath.Clean(tty) == tty {
		errs = append(errs, allow(tty, accessDevice))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, r, 0, 0); errno != 0 {
		return fmt.Errorf("landlock: %w", errno)
	}
	return fmt.Errorf("start %s: %w", bin, unix.Exec(bin, argv, env))
}
