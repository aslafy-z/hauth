//go:build !linux

package remote

import "errors"

const (
	fenceABI   = 6
	socketsABI = 9
)

func landlockABI() int { return 0 }

func writable(string) bool { return false }

func confine(_, _ []string, _ string, _, _ []string) error {
	return errors.New("fences are only supported on Linux")
}
