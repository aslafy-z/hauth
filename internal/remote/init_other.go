//go:build !linux

package remote

import "errors"

func runAsInit(string, []string, bool) error {
	return errors.New("containers are only supported on Linux")
}
