package remote

import (
	"fmt"
	"os"
	"strings"
)

// KeepID is the option of Podman that lets hauth's user change the folders of
// whoever started the container. Podman without root makes that person the
// container's root otherwise, and a chown from inside would take the folders
// away from them. It is empty where it does not apply.
func KeepID() string {
	if _, err := os.Stat("/run/.containerenv"); err != nil {
		return ""
	}
	raw, _ := os.ReadFile("/proc/self/uid_map")
	if !starterIsRoot(string(raw)) {
		return ""
	}
	return fmt.Sprintf("--userns=keep-id:uid=%d,gid=%d", os.Getuid(), os.Getgid())
}

// OnMachine is what the machine of a container calls hauth's user and group.
func OnMachine() (uid, gid int) {
	uids, _ := os.ReadFile("/proc/self/uid_map")
	gids, _ := os.ReadFile("/proc/self/gid_map")
	return outside(string(uids), os.Getuid()), outside(string(gids), os.Getgid())
}

// starterIsRoot tells from the uid_map of a container whether its root is the
// user of the machine who started it.
func starterIsRoot(idMap string) bool {
	var inside, out, count int
	n, _ := fmt.Sscan(idMap, &inside, &out, &count)
	return n == 3 && inside == 0 && out != 0 && count == 1
}

// outside translates an id with a uid_map or a gid_map.
func outside(idMap string, id int) int {
	for line := range strings.Lines(idMap) {
		var inside, out, count int
		if n, _ := fmt.Sscan(line, &inside, &out, &count); n == 3 && id >= inside && id-inside < count {
			return out + id - inside
		}
	}
	return id
}
