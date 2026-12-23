package remote

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// runAsInit runs a command as a container's first process has to: pass on
// the stop signal and collect orphaned children, so that no init helper is
// needed in the image or on the host. It returns the command's failure.
func runAsInit(bin string, argv []string) error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGHUP)
	// A terminal sends these to the command itself.
	signal.Ignore(syscall.SIGINT, syscall.SIGQUIT)
	pid, err := syscall.ForkExec(bin, argv, &syscall.ProcAttr{
		Env:   os.Environ(),
		Files: []uintptr{0, 1, 2},
	})
	if err != nil {
		return fmt.Errorf("start %s: %w", bin, err)
	}
	go func() {
		for range stop {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
	}()
	for {
		var status syscall.WaitStatus
		got, err := syscall.Wait4(-1, &status, 0, nil)
		switch {
		case err == syscall.EINTR:
			continue
		case err != nil:
			return fmt.Errorf("wait for %s: %w", bin, err)
		case got != pid:
			continue
		case status.Signaled():
			return fmt.Errorf("%s ended by %s", argv[0], status.Signal())
		case status.ExitStatus() != 0:
			return fmt.Errorf("%s exited with %d", argv[0], status.ExitStatus())
		}
		return nil
	}
}
