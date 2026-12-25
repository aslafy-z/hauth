package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// containerUser is the user that hauth's images have.
const containerUser = "agent"

// nameUser gives an unknown user the name and home of the image's own, in a
// passwd file that anybody may write. `docker run --user 1026:100` starts
// hauth as such a user, for whom ssh, sudo and Python refuse to work. It
// returns the home, or nothing when there is no name to give.
func nameUser(passwd string, uid, gid int) (home string, err error) {
	raw, err := os.ReadFile(passwd)
	if err != nil {
		return "", err
	}
	lines := strings.SplitAfter(string(raw), "\n")
	named := -1
	for i, line := range lines {
		f := strings.Split(line, ":")
		if len(f) != 7 {
			continue
		}
		if f[2] == strconv.Itoa(uid) {
			return "", nil
		}
		if f[0] == containerUser {
			f[2], f[3] = strconv.Itoa(uid), strconv.Itoa(gid)
			lines[i], home, named = strings.Join(f, ":"), f[5], i
		}
	}
	if named < 0 {
		return "", nil
	}
	if err := os.WriteFile(passwd, []byte(strings.Join(lines, "")), 0o644); err != nil {
		return "", fmt.Errorf("give the user %d a name: %w", uid, err)
	}
	return home, nil
}
