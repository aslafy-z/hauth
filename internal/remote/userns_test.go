package remote

import "testing"

func TestUserNamespaces(t *testing.T) {
	const (
		none     = "         0          0 4294967295\n"
		rootless = "         0       1000          1\n         1     100000      65536\n"
		keepID   = "         0          1       1000\n      1000          0          1\n      1001       1001      64536\n"
		remap    = "         0     100000      65536\n"
	)
	for name, tc := range map[string]struct {
		idMap   string
		started bool
		uid     int
	}{
		"no namespace":             {none, false, 1000},
		"no such file":             {"", false, 1000},
		"without root":             {rootless, true, 100999},
		"Podman with keep-id":      {keepID, false, 0},
		"Docker with userns-remap": {remap, false, 101000},
	} {
		if got := starterIsRoot(tc.idMap); got != tc.started {
			t.Errorf("%s: its root is who started it: %v", name, got)
		}
		if got := outside(tc.idMap, 1000); got != tc.uid {
			t.Errorf("%s: 1000 is %d outside, want %d", name, got, tc.uid)
		}
	}
}
