// Package common holds the shared configuration and exec plumbing used by
// every harness adapter.
package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/bundle"
	"github.com/aslafy-z/hauth/internal/source"
)

// Runner abstracts command execution so probes are testable without the
// real CLIs installed. err is reserved for failures to run at all (binary
// missing, context canceled); a non-zero exit is reported via exitCode.
type Runner func(ctx context.Context, name string, args ...string) (stdout, stderr string, exitCode int, err error)

// cappedBuffer keeps the first megabytes: the output may come from a place an
// agent controls.
type cappedBuffer struct{ buf bytes.Buffer }

const maxOutput = 8 << 20

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := maxOutput - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }

// ExecRunner is the default Runner backed by os/exec.
func ExecRunner(ctx context.Context, name string, args ...string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb cappedBuffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	cmd.WaitDelay = 2 * time.Second // what it leaves running can hold its output open
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
			err = nil
		} else {
			code = -1
		}
	}
	return out.String(), errb.String(), code, err
}

// Config is passed to every adapter constructor.
type Config struct {
	Home     string
	StateDir string
	Runner   Runner
	// Answers tells whether a server can be reached; replaced in tests.
	Answers func(ctx context.Context, host string) bool
}

// Complete fills zero fields with defaults.
func (c Config) Complete() Config {
	if c.Home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			c.Home = h
		}
	}
	if c.StateDir == "" {
		c.StateDir = source.StateDir()
	}
	if c.Runner == nil {
		c.Runner = ExecRunner
	}
	if c.Answers == nil {
		c.Answers = answers
	}
	return c
}

// Run invokes the configured Runner.
func (c Config) Run(ctx context.Context, name string, args ...string) (string, string, int, error) {
	return c.Runner(ctx, name, args...)
}

// Abs resolves a slash-separated home-relative path.
func (c Config) Abs(rel string) string {
	return filepath.Join(c.Home, filepath.FromSlash(rel))
}

// RemoveFiles deletes every existing file matching the adapter's patterns.
// Only files under home that match are touched, with what they link to.
func RemoveFiles(home string, patterns []string) error {
	rels, err := bundle.ExpandGlobs(home, patterns)
	if err != nil {
		return err
	}
	var errs []error
	for _, rel := range rels {
		errs = append(errs, bundle.Remove(home, rel))
	}
	return errors.Join(errs...)
}

// EnvManagedError explains why logout is impossible for env-sourced auth:
// hauth cannot unset another process's environment.
func EnvManagedError(vars []string) error {
	return fmt.Errorf("credentials are set by the environment (%s); remove the variable from your workspace configuration instead", strings.Join(vars, ", "))
}
