//go:build !linux

package remote

import (
	"errors"
	"time"
)

const (
	fenceABI   = 6
	socketsABI = 9
)

func landlockABI() int { return 0 }

func writable(string) bool { return false }

var errNoFence = errors.New("fences are only supported on Linux")

func confine(_, _ []string, _ string, _, _ []string) error { return errNoFence }

func hold(string, []string, time.Duration) error { return errNoFence }
