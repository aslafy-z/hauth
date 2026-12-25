package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// The number of an agent that ended may be that of anything by now.
func TestKillNotedSparesOthers(t *testing.T) {
	file := filepath.Join(t.TempDir(), "running", "claude-shop-1")
	c := exec.Command("/bin/sleep", "600")
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- c.Wait() }()
	note(file, c.Process.Pid)
	mine, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, append(mine[:len(mine)-2], '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	killNoted(file)
	if err := syscall.Kill(c.Process.Pid, 0); err != nil {
		t.Fatalf("it ended a process that started at another time: %v", err)
	}
	note(file, c.Process.Pid)
	killNoted(file)
	if err := <-ended; err == nil || c.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Errorf("the agent left behind: %v", err)
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("the note is still there")
	}
}
