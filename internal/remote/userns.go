package remote

import (
	"fmt"
	"os"
	"strings"
)

// Unmapped is who owns the files of users that a container does not have.
const Unmapped = 65534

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

// IsStarter tells whether hauth's user is the person who started the container,
// as with KeepID.
func IsStarter() bool {
	raw, _ := os.ReadFile("/proc/self/uid_map")
	return isStarter(string(raw), os.Getuid())
}

// OnMachine is what the machine of a container calls hauth's user and group,
// for a chown there.
func OnMachine() string {
	if IsStarter() {
		return `"$(id -u):$(id -g)"`
	}
	uids, _ := os.ReadFile("/proc/self/uid_map")
	gids, _ := os.ReadFile("/proc/self/gid_map")
	return fmt.Sprintf("%d:%d", outside(string(uids), os.Getuid()), outside(string(gids), os.Getgid()))
}

// starterIsRoot tells from the uid_map of a container whether its root is the
// user of the machine who started it.
func starterIsRoot(idMap string) bool {
	var inside, out, count int
	n, _ := fmt.Sscan(idMap, &inside, &out, &count)
	return n == 3 && inside == 0 && out != 0 && count == 1
}

// isStarter reads the uid_map of a container inside the namespace of Podman,
// whose root is the person who started it.
func isStarter(idMap string, uid int) bool { return uid != 0 && outside(idMap, uid) == 0 }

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
