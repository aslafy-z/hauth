package file

import (
	"os"
	"path/filepath"
	"syscall"
)

// Shared reports whether a store is on another disk than home: storage that
// other machines may have too. The folder of the store may not exist yet.
func Shared(root, home string) bool {
	a, okA := disk(root)
	b, okB := disk(home)
	return okA && okB && a != b
}

func disk(path string) (uint64, bool) {
	for {
		info, err := os.Stat(path)
		if err == nil {
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return 0, false
			}
			return uint64(st.Dev), true //nolint:unconvert,gosec // int32 on macOS
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0, false
		}
		path = parent
	}
}
