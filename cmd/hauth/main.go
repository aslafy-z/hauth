// Command hauth runs coding agents on a server through their vendors' remote
// control, signs their CLIs in without a browser, and keeps those logins in a
// per-user store.
package main

import (
	"fmt"
	"os"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
