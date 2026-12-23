// Command hauth runs coding agents on a server through their vendors' remote
// control, signs their CLIs in without a browser, and keeps those logins in a
// per-user store.
package main

import (
	"fmt"
	"os"
	"strconv"
)

func main() {
	findSession("/run/user")
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// findSession points systemctl and podman at the user's systemd session, which
// a shell opened with sudo or su does not know about.
func findSession(root string) {
	if os.Getenv("XDG_RUNTIME_DIR") != "" {
		return
	}
	dir := root + "/" + strconv.Itoa(os.Getuid())
	if _, err := os.Stat(dir + "/bus"); err == nil {
		_ = os.Setenv("XDG_RUNTIME_DIR", dir)
	}
}
