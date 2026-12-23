package remote

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// CodexExec runs `codex args...` with its output going to the journal and
// returns its exit code.
type CodexExec func(ctx context.Context, args ...string) (int, error)

// Codex daemon checks: its self-updater restarts the daemon, so a few
// missed checks are normal.
const (
	codexPoll   = 20 * time.Second
	codexMisses = 3
)

// HoldCodex starts Codex's remote control daemon and stays in the foreground
// for as long as it lives, so systemd can supervise a process that puts
// itself in the background. The daemon form is needed because `codex
// remote-control pair` cannot reach a server started with --no-daemon.
func HoldCodex(ctx context.Context, run CodexExec, poll time.Duration) error {
	if poll == 0 {
		poll = codexPoll
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		_, _ = run(stop, "remote-control", "stop")
	}()
	if code, err := run(ctx, "remote-control", "start"); err != nil || code != 0 {
		if ctx.Err() != nil {
			return nil
		}
		return errors.Join(fmt.Errorf("codex remote-control start exited with %d", code), err)
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	misses := 0
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if code, err := run(ctx, "app-server", "daemon", "version"); err == nil && code == 0 {
				misses = 0
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			if misses++; misses >= codexMisses {
				return errors.New("the codex daemon stopped")
			}
		}
	}
}
