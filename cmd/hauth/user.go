package main

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// containerUser is the user that hauth's images have.
const containerUser = "agent"

// nameUser gives the user that `docker run --user` chose the home of the
// image's own, and its name when the image does not know them: ssh, sudo and
// Python refuse to work for somebody without a name. A home that was chosen, or
// that a volume keeps, stays. It returns the new home, or nothing; with an
// error, the home is good and the name is missing.
//
// Only hauth's image lets anybody write its passwd file. That of a machine is
// never touched, even by root.
func nameUser(passwd string, uid, gid int, chosen string, onVolume func(home string) bool) (home string, err error) {
	info, err := os.Stat(passwd)
	if err != nil || info.Mode()&0o002 == 0 {
		return "", err
	}
	raw, err := os.ReadFile(passwd)
	if err != nil {
		return "", err
	}
	users := [][]string{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		users = append(users, strings.Split(line, ":"))
	}
	find := func(field int, value string) []string {
		i := slices.IndexFunc(users, func(f []string) bool { return len(f) == 7 && f[field] == value })
		if i < 0 {
			return nil
		}
		return users[i]
	}
	own, known := find(0, containerUser), find(2, strconv.Itoa(uid))
	switch {
	case own == nil:
		return "", nil
	case known == nil:
		own[2], own[3] = strconv.Itoa(uid), strconv.Itoa(gid)
		if chosen != "" && chosen != "/" { // where Docker puts those it does not know
			own[5] = chosen
		}
	case known[0] == containerUser || chosen != known[5] || onVolume(known[5]):
		return "", nil
	default:
		known[5], known[6] = own[5], own[6]
	}
	lines := make([]string, len(users))
	for i, f := range users {
		lines[i] = strings.Join(f, ":")
	}
	if err := os.WriteFile(passwd, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		return own[5], fmt.Errorf("the user %d has no name here, and ssh and sudo refuse to work without. For docker exec, start the container with -e HOME=%s -e HAUTH_USER=%s: %w", uid, own[5], containerUser, err)
	}
	return own[5], nil
}
