package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aslafy-z/hauth/internal/version"
)

func TestNewerRelease(t *testing.T) {
	defer func(was string) { version.Version = was }(version.Version)
	version.Version = "0.3.0"
	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32
		var latest atomic.Value // "" when it cannot be known
		latest.Store("")
		a := newApp(t, Config{Home: t.TempDir(), Latest: func(context.Context) (string, error) {
			asked.Add(1)
			if v := latest.Load().(string); v != "" {
				return v, nil
			}
			return "", errors.New("no network")
		}})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go a.watchReleases(ctx)
		see := func(when, want string, times int32) {
			t.Helper()
			synctest.Wait()
			if got := a.newerRelease(); got != want || asked.Load() != times {
				t.Errorf("%s: says %q is out, asked %d times", when, got, asked.Load())
			}
		}
		see("without network", "", 1)
		latest.Store("0.3.0")
		time.Sleep(time.Hour)
		see("on the latest", "", 2)
		latest.Store("0.3.1")
		time.Sleep(23 * time.Hour)
		see("the same day", "", 2)
		time.Sleep(time.Hour)
		see("the next day", "0.3.1", 3)
		latest.Store("")
		time.Sleep(24 * time.Hour)
		see("network lost", "0.3.1", 4)
	})
}
