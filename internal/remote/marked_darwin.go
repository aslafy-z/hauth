package remote

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// macOS hides the environment of some programs, so there is no mark to look
// for: a file keeps the process of each agent, with the time it started since
// its number is given again to others.

func killMarked(string) {}

func note(file string, pid int) {
	if started := startOf(pid); started != "" {
		_ = os.MkdirAll(filepath.Dir(file), 0o700)
		_ = os.WriteFile(file, fmt.Appendf(nil, "%d %s\n", pid, started), 0o600)
	}
}

// killNoted ends the agent that a file tells of, with its process group.
func killNoted(file string) {
	data, err := os.ReadFile(file)
	if err != nil {
		return
	}
	var pid int
	var started string
	if _, err := fmt.Sscan(string(data), &pid, &started); err == nil && pid > 1 && startOf(pid) == started {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	_ = os.Remove(file)
}

func startOf(pid int) string {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(p.Proc.P_pid) != pid {
		return ""
	}
	return fmt.Sprintf("%d.%06d", p.Proc.P_starttime.Sec, p.Proc.P_starttime.Usec)
}
