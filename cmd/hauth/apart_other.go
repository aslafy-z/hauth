//go:build !linux

package main

import (
	"errors"
	"os/exec"
)

func runApart(*exec.Cmd) error { return errors.New("only supported on Linux") }
