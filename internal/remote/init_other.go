//go:build !linux

package remote

import "errors"

func runAsInit(string, []string, bool) error {
	return errors.New("containers are only supported on Linux")
}

// RunAsInit is for containers.
func RunAsInit([]string) error { return runAsInit("", nil, false) }
