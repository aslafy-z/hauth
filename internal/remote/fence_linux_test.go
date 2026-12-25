package remote

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// newFence is a home without systemd with an agent in a fence, on ~/shop. What
// runs in the fence is this test program, see TestMain.
func newFence(t *testing.T) (m *Manager, home, id string) {
	t.Helper()
	if landlockABI() < fenceABI {
		t.Skip("this kernel has no fence")
	}
	m, home = newContainer(t, "exec sleep 60")
	old := daemonSockets
	daemonSockets = nil
	t.Cleanup(func() { daemonSockets = old })
	m.cfg.PageLocked = func() error { return nil }
	m.cfg.Self = os.Args[0]
	s, err := m.Resolve(Spec{Harness: "claude", Dir: mkdir(t, home, "shop"), Place: PlaceFence})
	if err != nil {
		t.Fatal(err)
	}
	unit, err := m.render(s)
	if err != nil {
		t.Fatal(err)
	}
	mkdir(t, m.unitDir())
	if err := os.WriteFile(filepath.Join(m.unitDir(), unitName(s.ID())), []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
	return m, home, s.ID()
}

func fenceCommand(m *Manager, home, id, script string) *exec.Cmd {
	argv := m.fenced(id, "sh", "-c", script)
	c := exec.Command(argv[0], argv[1:]...)
	c.Env = append(os.Environ(), "HAUTH_TEST_FENCE="+home, "API_TOKEN=s3cret", "LC_TIME=C", "PATH="+home+"/.local/bin:/usr/bin:/bin")
	return c
}

func TestFence(t *testing.T) {
	m, home, id := newFence(t)
	mkdir(t, home, "blog")
	for name, text := range map[string]string{"blog/secret": "s3cret", ".local/share/hauth/page.key": "s3cret"} {
		mkdir(t, filepath.Dir(filepath.Join(home, name)))
		if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bystander := exec.Command(os.Args[0])
	bystander.Env = []string{"TOKEN=s3cret", "HAUTH_TEST_TRACEABLE=1"}
	ready, err := bystander.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := bystander.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bystander.Process.Kill(); _ = bystander.Wait() })
	if _, err := ready.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	pid := strconv.Itoa(bystander.Process.Pid)
	if env, err := os.ReadFile("/proc/" + pid + "/environ"); err != nil || !strings.Contains(string(env), "s3cret") {
		t.Fatalf("nothing to refuse: the bystander cannot be read from outside either: %v", err)
	}

	run := func(script string) string {
		out, _ := fenceCommand(m, home, id, script).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	for what, script := range map[string]string{
		"its folder":        `pwd | grep -q /shop$ && echo a > f && mkdir d && mv f d/g && ln -s g d/h && cat d/h`,
		"its home":          `mkdir -p ~/.config && echo a > ~/.config/x && cat ~/.config/x`,
		"temporary files":   `f=$(mktemp) && echo a > "$f" && mv "$f" moved && cat moved`,
		"programs, devices": `echo a > /dev/null && head -c1 /dev/urandom | wc -c | tr 1 a`,
		"language":          `[ "$LC_TIME" = C ] && echo a`,
	} {
		if got := run(script); got != "a" {
			t.Errorf("%s: %q", what, got)
		}
	}
	for what, script := range map[string]string{
		"another project":         "cat " + home + "/blog/secret",
		"writing there":           "echo a > " + home + "/blog/new && echo s3cret",
		"emptying a file there":   "truncate -s0 " + home + "/blog/secret && echo s3cret",
		"the list of projects":    "ls " + home + " | grep blog && echo s3cret",
		"the page's key":          "cat " + home + "/.local/share/hauth/page.key",
		"a way through a link":    "ln -s " + home + "/blog l; cat l/secret",
		"a way through a process": "cat /proc/" + pid + "/root" + home + "/blog/secret /proc/" + pid + "/environ",
		"hauth's variables":       "env",
		"signals":                 "kill " + pid + " && echo s3cret",
		"common temporary files":  "touch /tmp/hauth-fence-test && echo s3cret",
		"terminals of others":     "ls /dev/pts && echo s3cret",
		"giving itself rights":    "chmod 777 " + home + "/blog " + home + "/blog/secret; cat " + home + "/blog/secret",
	} {
		if got := run(script); strings.Contains(got, "s3cret") {
			t.Errorf("%s: %q", what, got)
		}
	}
	if err := os.Rename(filepath.Join(home, "shop"), filepath.Join(home, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "blog"), filepath.Join(home, "shop")); err != nil {
		t.Fatal(err)
	}
	if got := run("cat secret"); !strings.Contains(got, "not the folder it was") {
		t.Errorf("a folder replaced by a link: %q", got)
	}
}

// What an agent starts ends with it, also when it hides from its group and has
// removed the mark of its environment.
func TestFenceLeavesNothing(t *testing.T) {
	m, home, id := newFence(t)
	hide := `env -i setsid sleep 61 & (env -i setsid sh -c 'setsid sleep 61 & sleep 61' &) ; sleep 0.3; `
	left := func() (pids []string) {
		out, _ := exec.Command("pgrep", "-f", "^sleep 61$").Output()
		for _, pid := range strings.Fields(string(out)) {
			if dir, _ := os.Readlink("/proc/" + pid + "/cwd"); dir == filepath.Join(home, "shop") {
				pids = append(pids, pid)
			}
		}
		return pids
	}
	if out, err := fenceCommand(m, home, id, hide+"echo done").CombinedOutput(); err != nil || string(out) != "done\n" {
		t.Fatalf("%s, %v", out, err)
	}
	if got := left(); got != nil {
		t.Errorf("after its end: %q", got)
	}

	c := fenceCommand(m, home, id, hide+"echo ready; sleep 61")
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := out.Read(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	if got := left(); len(got) < 4 {
		t.Errorf("nothing to end: %q", got)
	}
	_ = c.Process.Signal(syscall.SIGTERM)
	_ = c.Wait()
	if got := left(); got != nil {
		t.Errorf("after a stop: %q", got)
	}
	if tmps, _ := os.ReadDir(m.fenceTmps()); len(tmps) != 0 {
		t.Errorf("temporary folders stay: %v", tmps)
	}
}

func TestFenceNeedsNoWayAround(t *testing.T) {
	m, home, id := newFence(t)
	if err := m.Fence(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.job(id); err != nil {
		t.Fatal(err)
	}
	refuses := func(want string) {
		t.Helper()
		if err := m.Fence(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Fence = %v, want %q", err, want)
		}
		if _, err := m.job(id); err == nil {
			t.Error("the agent starts")
		}
	}
	m.cfg.PageLocked = func() error { return errors.New("no access key") }
	refuses("no access key")
	m.cfg.PageLocked = nil
	refuses("nothing says")
	m.cfg.PageLocked = func() error { return nil }

	real := landlockABI
	t.Cleanup(func() { landlockABI = real })
	landlockABI = func() int { return fenceABI - 1 }
	refuses("Linux 6.12")

	landlockABI = func() int { return socketsABI - 1 }
	socket := filepath.Join(home, "docker.sock")
	if err := os.WriteFile(socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	daemonSockets = []string{socket}
	refuses("docker.sock")
	daemonSockets = nil

	if err := m.checkCodex(Spec{Harness: "codex"}); err == nil || !strings.Contains(err.Error(), "shop could leave its project") {
		t.Errorf("Codex beside a fence: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.unitDir(), unitName("codex")), []byte("[X-Hauth]\nHarness=codex\nDir="+home+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refuses("asking Codex")
	landlockABI = func() int { return socketsABI }
	if err := m.Fence(); err != nil {
		t.Errorf("with a kernel that closes sockets: %v", err)
	}
	systemdDir = home
	refuses("container")
}

func TestFenceCommands(t *testing.T) {
	m, home, id := newFence(t)
	registerCLIs(home)
	for what, get := range map[string]func() ([]string, error){
		"login":  func() ([]string, error) { am, err := m.Login(id, SignIn{}); return am.Argv, err },
		"logout": func() ([]string, error) { am, err := m.Logout(id, SignIn{}); return am.Argv, err },
		"shell":  func() ([]string, error) { am, err := m.Shell(context.Background(), id); return am.Argv, err },
		"pair":   func() ([]string, error) { am, err := m.Connect(id); return am.Argv, err },
		"update": func() ([]string, error) { am, err := m.Update(id); return am.Argv, err },
		"serve":  func() ([]string, error) { j, err := m.job(id); return j.argv, err },
	} {
		argv, err := get()
		if err != nil || !slices.Equal(argv[:5], []string{m.cfg.Self, "remote", "fenced", id, "--"}) {
			t.Errorf("%s: %q, %v", what, argv, err)
		}
	}
	if am, err := m.Allow(id); err != nil || am.Grace < stopGrace || !am.Untrusted {
		t.Errorf("the one that keeps the fence is killed before what is inside: %+v, %v", am, err)
	}
	if r := (Remote{Place: PlaceFence}); !r.SharesLogin() || !r.Sandboxed() {
		t.Error("a fenced agent uses the login of the sandboxes")
	}
}

// An agent in a fence can open the socket, but not read the key beside it.
func TestSocketWantsItsKey(t *testing.T) {
	m, _ := newContainer(t, "exec sleep 60")
	supervise(t, m)
	if !(client{m.socketPath()}).answers(context.Background()) {
		t.Fatal("a shell gets no answer")
	}
	conn, err := net.Dial("unix", m.socketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte(`{"ids":["claude-shop"]}`)); err != nil {
		t.Fatal(err)
	}
	if out, _ := io.ReadAll(conn); !strings.Contains(string(out), "only a shell") {
		t.Errorf("without the key: %s", out)
	}
}
