//go:build linux || darwin

package remote

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
)

// newContainer is a home on a machine without systemd, with a claude that is
// a shell script.
func newContainer(t *testing.T, script string) (*Manager, string) {
	t.Helper()
	m, f, home := newTest(t)
	f.down = true
	old := systemdDir
	systemdDir = filepath.Join(home, "absent")
	t.Cleanup(func() { systemdDir = old })
	mask := syscall.Umask(0)
	syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(mask) })
	if err := os.WriteFile(filepath.Join(home, ".local", "bin", "claude"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return m, home
}

// supervise runs m's agents until the returned function is called.
func supervise(t *testing.T, m *Manager) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := m.Supervise(ctx, t.Logf)
	stop = func() {
		cancel()
		<-done
		m.own.Store(nil)
	}
	t.Cleanup(stop)
	if !m.RunsAgents() {
		t.Fatal("hauth does not run the agents")
	}
	return stop
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("never happened: " + what)
}

func alive(pidFile string) bool {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return false
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if runtime.GOOS != "linux" {
		// macOS shows a killed process for a few milliseconds more.
		for range 50 {
			if pid <= 0 || syscall.Kill(pid, 0) != nil {
				return false
			}
			time.Sleep(2 * time.Millisecond)
		}
		return true
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	return err == nil && !strings.Contains(string(stat), ") Z ")
}

func TestSupervisorRunsAgentsWithoutSystemd(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "would-replace-the-login")
	m, home := newContainer(t, `echo "key=$ANTHROPIC_API_KEY args=$*"
echo 'https://claude.ai/code?environment=env_1'
$APART sh -c 'echo $$ > "$HOME_OF_TEST/left"; exec sleep 600' &
echo $$ > "$HOME_OF_TEST/server"
trap 'exit 0' TERM
sleep 600 & wait
`)
	t.Setenv("HOME_OF_TEST", home)
	if runtime.GOOS == "linux" { // the only one where hauth finds what left the group
		t.Setenv("APART", "setsid")
	}
	ctx := context.Background()
	if err := m.Available(ctx); !errors.Is(err, errNotServed) {
		t.Fatalf("without hauth agent: %v", err)
	}
	stop := supervise(t, m)

	if _, err := m.Add(ctx, Spec{Harness: "claude", Dir: "shop", Place: PlaceContainer}, io.Discard); !errors.Is(err, errNeedsSystemd) {
		t.Errorf("a container inside this one: %v", err)
	}
	id, err := m.Add(ctx, Spec{Harness: "claude", Dir: "shop"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	left, server := filepath.Join(home, "left"), filepath.Join(home, "server")
	eventually(t, "the agent runs", func() bool { return alive(left) && alive(server) && only(t, m).Link != "" })
	if r := only(t, m); r.State != StateRunning || r.Link != "https://claude.ai/code?environment=env_1" || r.Since.IsZero() {
		t.Errorf("running agent = %+v", r)
	}
	if log := strings.Join(m.Log(ctx, id, 10), "\n"); !strings.Contains(log, "key= args=remote-control --name shop") {
		t.Errorf("log = %q", log)
	}

	// A shell of the same machine goes through the hauth that runs the agents.
	shell := New(m.cfg)
	if err := shell.Systemd(ctx); !errors.Is(err, ErrNoSystemd) {
		t.Errorf("Systemd = %v", err)
	}
	if r := only(t, shell); r.State != StateRunning || r.Link == "" {
		t.Errorf("from a shell = %+v", r)
	}
	if err := shell.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	if alive(server) || alive(left) {
		t.Error("something survived the stop")
	}
	if r := only(t, m); r.State != StateStopped || !m.Stopped(ctx, id) || !shell.Stopped(ctx, id) {
		t.Errorf("stopped agent = %+v", r)
	}

	// What its owner stopped stays so, and the others start with hauth.
	stop()
	stop = supervise(t, m)
	if r := only(t, m); r.State != StateStopped {
		t.Errorf("after a restart = %+v", r)
	}
	if err := m.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it starts again", func() bool { return alive(server) })
	stop()
	if alive(server) || alive(left) {
		t.Error("an agent survived hauth")
	}
	supervise(t, m)
	eventually(t, "it starts with hauth", func() bool { return alive(server) })
	if err := m.Remove(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if list, err := m.List(ctx); err != nil || len(list) != 0 || alive(server) {
		t.Errorf("after its removal: %+v, %v", list, err)
	}
}

func TestSupervisorTriesAgain(t *testing.T) {
	m, home := newContainer(t, `[ -e "$HOME_OF_TEST/ok" ] || { echo "no login"; exit 3; }
trap 'echo bye; exit' TERM
touch "$HOME_OF_TEST/up"
while :; do sleep .05; done
`)
	t.Setenv("HOME_OF_TEST", home)
	ctx := context.Background()
	supervise(t, m)
	if _, err := m.Add(ctx, Spec{Harness: "claude", Dir: "shop"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the failure shows", func() bool { return only(t, m).State == StateRetrying })
	if r := only(t, m); strings.Join(r.Log, "|") != "no login" {
		t.Errorf("log = %q", r.Log)
	}
	if err := os.WriteFile(filepath.Join(home, "ok"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Wake(ctx, func(Remote) bool { return true }); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it runs at once", func() bool {
		_, err := os.Stat(filepath.Join(home, "up"))
		return err == nil && only(t, m).State == StateRunning
	})

	// Its CLI disappears: the page says so, whatever the old server said last.
	if err := os.Remove(filepath.Join(home, ".local", "bin", "claude")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	if err := m.Restart(ctx, only(t, m).ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the missing CLI shows", func() bool {
		return strings.Contains(strings.Join(only(t, m).Log, "|"), "claude is not installed")
	})
}

func TestSupervisorEndsWhatAKilledOneLeft(t *testing.T) {
	m, home := newContainer(t, "exec sleep 600\n")
	ctx := context.Background()
	stop := supervise(t, m)
	id, err := m.Add(ctx, Spec{Harness: "claude", Dir: "shop"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	stop()
	pid, err := syscall.ForkExec("/bin/sleep", []string{"sleep", "600"}, &syscall.ProcAttr{
		Env: []string{ownerVar + "=" + home + ":" + id}, Sys: &syscall.SysProcAttr{Setsid: true}})
	if err != nil {
		t.Fatal(err)
	}
	note((&supervisor{home: home}).noted(id), pid)
	supervise(t, m)
	var status syscall.WaitStatus
	eventually(t, "the orphan ends", func() bool {
		got, _ := syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
		return got == pid
	})
	if status.Signal() != syscall.SIGKILL {
		t.Errorf("it ended by %v", status.Signal())
	}
}

func TestOnlyOneHauthRunsTheAgents(t *testing.T) {
	m, _ := newContainer(t, "exec sleep 600\n")
	stop := supervise(t, m)
	second := New(m.cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := second.Supervise(ctx, t.Logf)
	if second.RunsAgents() {
		t.Error("two of them run the agents")
	}
	if err := second.Available(ctx); err != nil {
		t.Errorf("the second one: %v", err)
	}
	stop()
	eventually(t, "the second one takes over", second.RunsAgents)
	cancel()
	<-done
}

func TestPrintedKeepsTheEnd(t *testing.T) {
	p := &printed{}
	for i := range tailLines + 5 {
		_, _ = io.WriteString(p, strconv.Itoa(i)+"\n")
	}
	if got := p.since(time.Time{}, 2); got != "2003\n2004\n" {
		t.Errorf("last two = %q", got)
	}
	if len(p.lines) != tailLines || p.since(time.Now(), 5) != "" {
		t.Errorf("%d lines kept", len(p.lines))
	}
}

// Starting an agent that runs leaves alone the wait before its next try.
func TestSupervisorStartWhileItRuns(t *testing.T) {
	m, home := newContainer(t, `while [ ! -e "$HOME_OF_TEST/end" ]; do sleep 0.02; done
echo bye
`)
	t.Setenv("HOME_OF_TEST", home)
	ctx := context.Background()
	supervise(t, m)
	id, err := m.Add(ctx, Spec{Harness: "claude", Dir: "shop"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "it runs", func() bool { return only(t, m).State == StateRunning })
	if err := m.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "end"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it waits", func() bool { return only(t, m).State == StateRetrying })
	time.Sleep(300 * time.Millisecond)
	if got := m.own.Load().output(ctx, id, time.Time{}, 10); strings.Count(got, "bye") != 1 {
		t.Errorf("it did not wait: %q", got)
	}
}

func TestSupervisorTellsASlowStop(t *testing.T) {
	m, home := newContainer(t, `trap 'while [ ! -e "$HOME_OF_TEST/end" ]; do sleep 0.02; done; exit 0' TERM
echo "https://claude.ai/code?environment=env_1"
while :; do sleep 0.02; done
`)
	t.Setenv("HOME_OF_TEST", home)
	ctx := context.Background()
	supervise(t, m)
	id, err := m.Add(ctx, Spec{Harness: "claude", Dir: "shop"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	runs := func() bool { r := only(t, m); return r.State == StateRunning && !r.Stopping && r.Link != "" }
	eventually(t, "it runs", runs)
	if err := m.Restart(ctx, id); err != nil {
		t.Fatal(err)
	}
	if r := only(t, m); r.State == StateRunning || !r.Stopping {
		t.Errorf("while the old one ends = %+v", r)
	}
	if err := os.WriteFile(filepath.Join(home, "end"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it runs again", runs)
	if err := m.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	if r := only(t, m); r.State != StateStopped || r.Stopping {
		t.Errorf("stopped = %+v", r)
	}
}

type flakyListener struct {
	net.Listener
	failed bool
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if !l.failed {
		l.failed = true
		return nil, syscall.EMFILE
	}
	return l.Listener.Accept()
}

func TestSocketOutlivesAFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+keyBeside, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	over := make(chan struct{})
	go func() {
		(&supervisor{key: "k"}).accept(context.Background(), &flakyListener{Listener: ln})
		close(over)
	}()
	if !(client{path}).answers(context.Background()) {
		t.Error("no answer after a failed accept")
	}
	_ = ln.Close()
	<-over
}

// Remote Control refuses a login that comes from these variables.
func TestConnectDropsOtherLogins(t *testing.T) {
	m, _ := newContainer(t, "exec sleep 600\n")
	supervise(t, m)
	id, err := m.Add(context.Background(), Spec{Harness: "claude", Dir: "shop"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for name, method := range map[string]func(string) (adapter.Method, error){"connect": m.Connect, "allow": m.Allow} {
		if am, err := method(id); err != nil || !slices.Contains(am.Unset, "ANTHROPIC_API_KEY") {
			t.Errorf("%s: %+v, %v", name, am.Unset, err)
		}
	}
}

// A home that comes from a server can hold agents that ran in containers.
func TestSupervisorLetsGoOfAContainerFromAServer(t *testing.T) {
	m, home := newContainer(t, "sleep 600")
	bin := filepath.Join(home, ".local", "bin")
	t.Setenv("PATH", bin+":"+noPodman(t))
	m.cfg.Stream = nil                     // that PATH keeps it away from a real Podman
	podman := filepath.Join(bin, "podman") // the server has it
	if err := os.WriteFile(podman, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	spec, err := m.Resolve(Spec{Harness: "claude", Dir: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	spec.Place = PlaceContainer
	unit, err := m.render(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(podman); err != nil {
		t.Fatal(err)
	}
	record, wanted := filepath.Join(m.unitDir(), unitName(spec.ID())), m.wantsPath(spec.ID())
	write := func() {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(wanted), 0o755), os.WriteFile(record, []byte(unit), 0o644), os.Symlink(record, wanted)); err != nil {
			t.Fatal(err)
		}
	}
	write()
	supervise(t, m)
	if err := m.Remove(ctx, spec.ID(), false); err != nil {
		t.Errorf("remove: %v", err)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("its record is still there: %v", err)
	}
	write()
	if _, err := m.Add(ctx, Spec{Harness: "claude", Dir: "shop", Place: PlaceHost}, io.Discard); err != nil {
		t.Errorf("run it here instead: %v", err)
	}
	eventually(t, "it runs here", func() bool { r := only(t, m); return r.Place == PlaceHost && r.State == StateRunning })
}

// noPodman is a PATH with what the agents of these tests use, and no Podman.
func noPodman(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"sh", "sleep", "git"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skip(err)
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A full disk refuses the key at the start; the socket works once there is room.
func TestSocketComesLater(t *testing.T) {
	old := socketRetry
	socketRetry = 10 * time.Millisecond
	t.Cleanup(func() { socketRetry = old })
	m, _ := newContainer(t, "exec sleep 60")
	inTheWay := m.socketPath() + keyBeside
	mkdir(t, inTheWay, "x")
	stop := supervise(t, m)
	c := client{m.socketPath()}
	if c.answers(context.Background()) {
		t.Fatal("nothing was in the way")
	}
	if err := os.RemoveAll(inTheWay); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a shell gets an answer", func() bool { return c.answers(context.Background()) })

	key, err := os.ReadFile(inTheWay)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	supervise(t, m)
	if again, _ := os.ReadFile(inTheWay); string(again) != string(key) || !c.answers(context.Background()) {
		t.Errorf("the next start wants to write a key: %q, then %q", key, again)
	}
}

// One killed for lack of memory had no say, whatever it printed before.
func TestSupervisorSaysWhatWasKilled(t *testing.T) {
	m, _ := newContainer(t, "echo Ready\nkill -KILL $$\n")
	supervise(t, m)
	if _, err := m.Add(t.Context(), Spec{Harness: "claude", Dir: "shop"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the page says why", func() bool { return only(t, m).Why == "claude ended by killed" })
}
