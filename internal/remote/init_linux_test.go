package remote

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The helper process stands in for hauth as a container's first process.
func TestMain(m *testing.M) {
	if script := os.Getenv("HAUTH_TEST_INIT"); script != "" {
		if err := runAsInit("/bin/sh", []string{"sh", "-c", script}, true); err != nil {
			os.Stdout.WriteString(err.Error())
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv("HAUTH_TEST_TRACEABLE") != "" { // by any process, as where Yama is off
		_ = unix.Prctl(unix.PR_SET_PTRACER, unix.PR_SET_PTRACER_ANY, 0, 0, 0)
		os.Stdout.WriteString("ready")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	if home := os.Getenv("HAUTH_TEST_FENCE"); home != "" { // hauth remote fenced <id> -- <command>...
		systemdDir, daemonSockets = "/absent", nil
		m := New(Config{Home: home, Self: os.Args[0], PageLocked: func() error { return nil }})
		var err error
		if os.Args[3] == "--inside" {
			err = m.EnterFence(os.Args[5], os.Args[4], os.Args[7:])
		} else {
			err = m.HoldFence(os.Args[3], os.Args[5:])
		}
		if err != nil {
			os.Stdout.WriteString(err.Error())
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestRunAsInit(t *testing.T) {
	helper := func(script string) *exec.Cmd {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "HAUTH_TEST_INIT="+script)
		return cmd
	}
	if out, err := helper("exit 0").CombinedOutput(); err != nil {
		t.Errorf("success: %v %s", err, out)
	}
	if out, err := helper("exit 7").CombinedOutput(); err == nil || !strings.Contains(string(out), "exited with 7") {
		t.Errorf("failure: %v %s", err, out)
	}

	for _, script := range []string{"trap 'exit 0' TERM; echo ready; while :; do sleep 0.05; done", "echo ready; exec sleep 60"} {
		stopsWell(t, helper(script))
	}
}

// stopsWell stops a command that prints when it is ready.
func stopsWell(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Read(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("stop: %v", err)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Error("the stop signal was not passed on")
	}
}
