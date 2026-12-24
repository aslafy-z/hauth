package remote

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// RunAsInit runs this program again, below a parent that does what a
// container's first process has to.
func RunAsInit(argv []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return runAsInit(self, argv, false)
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// runAsInit runs a command as a container's first process has to: pass on
// the stop signal and collect orphaned children, so that no init helper is
// needed in the image or on the host. With quiet, a log does not get the
// repeats of the command's status. It returns the command's failure.
func runAsInit(bin string, argv []string, quiet bool) error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGHUP)
	if _, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS); err == nil {
		// A terminal sends these to the command itself.
		signal.Ignore(syscall.SIGINT, syscall.SIGQUIT)
	} else {
		signal.Notify(stop, syscall.SIGINT)
	}
	files := []uintptr{0, 1, 2}
	copied := make(chan struct{})
	close(copied)
	var fromCommand, toUs *os.File
	if quiet && !isTerminal(os.Stdout) {
		var err error
		if fromCommand, toUs, err = os.Pipe(); err != nil {
			return err
		}
		defer func() { _ = fromCommand.Close() }()
		files = []uintptr{0, toUs.Fd(), toUs.Fd()}
	}
	pid, err := syscall.ForkExec(bin, argv, &syscall.ProcAttr{Env: os.Environ(), Files: files})
	if toUs != nil {
		_ = toUs.Close()
	}
	if err != nil {
		return fmt.Errorf("start %s: %w", bin, err)
	}
	if fromCommand != nil {
		copied = make(chan struct{})
		go func() {
			defer close(copied)
			f := &frames{out: os.Stdout}
			_, _ = io.Copy(f, fromCommand)
			_ = f.Close()
		}()
	}
	// What the command left running can hold its output open.
	defer func() {
		select {
		case <-copied:
		case <-time.After(time.Second):
		}
	}()
	var stopped atomic.Bool
	go func() {
		for range stop {
			stopped.Store(true)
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
		case quiet && stopped.Load() && status.Signaled() && status.Signal() == syscall.SIGTERM:
			return nil // a server that was told to stop
		case status.Signaled():
			return fmt.Errorf("%s ended by %s", argv[0], status.Signal())
		case status.ExitStatus() != 0:
			return fmt.Errorf("%s exited with %d", argv[0], status.ExitStatus())
		}
		return nil
	}
}
