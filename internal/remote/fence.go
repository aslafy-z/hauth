package remote

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
)

// PlaceFence is beside hauth, as the same user, where the kernel keeps an agent
// and all that it starts to its folder and to the home that sandboxes share. It
// takes no right that hauth lacks, so it works inside a plain container, where
// Podman does not.
const PlaceFence = "fence"

// apart reports whether the agent runs apart from the host, with the home and
// the logins that sandboxes share.
func (s Spec) apart() bool { return s.sandboxed() || s.Place == PlaceFence }

// Fence reports why the kernel cannot keep agents to their project here, or
// nil. With systemd they get containers, which are better walls: there, a
// program of the same user can ask systemd to start anything.
func (m *Manager) Fence() error {
	if hasSystemd() {
		return errors.New("a fence is for places without systemd: use a container here")
	}
	abi := landlockABI()
	if abi < fenceABI {
		return errors.New("agents that see only their project need Linux 6.12 or later here")
	}
	// The page can start anything, and agents reach it.
	if m.cfg.PageLocked == nil {
		return errors.New("nothing says that the page is closed to agents")
	}
	if err := m.cfg.PageLocked(); err != nil {
		return err
	}
	if abi >= socketsABI {
		return nil
	}
	for _, path := range daemonSockets {
		if writable(path) {
			return fmt.Errorf("an agent would leave its project through %s: take it away, or use Linux 7.1", path)
		}
	}
	specs, err := m.specs()
	if err != nil {
		return err
	}
	if _, ok := specs["codex"]; ok {
		return errors.New("an agent would leave its project by asking Codex, which sees all of them: remove Codex, or use Linux 7.1")
	}
	return nil
}

// daemonSockets give root, or another user's rights, to who can write to them.
var daemonSockets = []string{"/var/run/docker.sock", "/run/podman/podman.sock", "/run/containerd/containerd.sock"}

// checkCodex refuses Codex beside fenced agents that could speak to it.
func (m *Manager) checkCodex(s Spec) error {
	if s.Harness != "codex" || landlockABI() >= socketsABI {
		return nil
	}
	specs, err := m.specs()
	if err != nil {
		return err
	}
	var kept []string
	for _, o := range specs {
		if o.Place == PlaceFence {
			kept = append(kept, o.Name)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	slices.Sort(kept)
	return fmt.Errorf("these agents could leave their project by asking Codex, which sees all of them: %s. Let them see the whole server first, or use Linux 7.1", strings.Join(kept, ", "))
}

// fenced is the command line that runs a command in an agent's fence. "hauth"
// stands for this program.
func (m *Manager) fenced(id string, command ...string) []string {
	return append([]string{m.cfg.Self, "remote", "fenced", id, "--"}, command...)
}

// fenceMethod runs a command in an agent's fence for a person.
func (m *Manager) fenceMethod(am adapter.Method, id string, command ...string) adapter.Method {
	am.Argv, am.Untrusted = m.fenced(id, command...), true
	am.Grace = stopGrace // longer than HoldFence takes to end all of it
	return am
}

// fenceTmps has the temporary folders of fences. /tmp has the files of others.
func (m *Manager) fenceTmps() string {
	return filepath.Join(m.cfg.Home, ".local", "share", "hauth", "tmp")
}

// ExitCode is how a command in a fence ended, when it was not a success.
type ExitCode int

func (c ExitCode) Error() string { return fmt.Sprintf("exit status %d", int(c)) }

// HoldFence runs a command in an agent's fence and stays outside, where the
// command cannot reach it. When the command ends, or this is told to stop, so
// does all that the command started.
func (m *Manager) HoldFence(id string, argv []string) error {
	if _, err := m.fencedSpec(id); err != nil {
		return err
	}
	if err := os.MkdirAll(m.fenceTmps(), 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(m.fenceTmps(), "")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	grace := time.Duration(0) // a shell does not listen
	if argv[0] == "hauth" {
		grace = stopGrace - 5*time.Second
	}
	return hold(m.cfg.Self, append([]string{"hauth", "remote", "fenced", "--inside", tmp, id, "--"}, argv...), grace)
}

func (m *Manager) fencedSpec(id string) (Spec, error) {
	s, err := m.known(id)
	if err != nil {
		return s, err
	}
	if s.Place != PlaceFence {
		return s, fmt.Errorf("%s does not run in a fence", id)
	}
	return s, m.Fence()
}

// EnterFence becomes a command that is kept to the folder of an agent, with tmp
// for its temporary files.
func (m *Manager) EnterFence(id, tmp string, argv []string) error {
	s, err := m.fencedSpec(id)
	if err != nil {
		return err
	}
	home := m.sandboxHome()
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	// The fence is around what the path leads to.
	if real, err := filepath.EvalSymlinks(s.Dir); err != nil || real != s.Dir {
		return errors.Join(fmt.Errorf("%s is not the folder it was", s.Dir), err)
	}
	if err := os.Chdir(s.Dir); err != nil {
		return err
	}
	env := m.fenceEnv(os.Environ(), home, tmp)
	os.Clearenv()
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	bin := m.cfg.Self
	if argv[0] != "hauth" {
		if bin, err = exec.LookPath(argv[0]); err != nil {
			return err
		}
	}
	return confine([]string{s.Dir, home, tmp}, []string{m.cfg.Self}, bin, argv, env)
}

// fenceKeeps are the variables an agent gets from hauth. The others can hold
// secrets, as those given to a container do.
var fenceKeeps = []string{"LANG", "LANGUAGE", "TZ", "TERM", "COLORTERM", ownerVar,
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy"}

func (m *Manager) fenceEnv(from []string, home, tmp string) []string {
	var env []string
	path := []string{filepath.Join(home, ".local", "bin")}
	for _, kv := range from {
		name, value, _ := strings.Cut(kv, "=")
		switch {
		case name == "PATH":
			for _, dir := range filepath.SplitList(value) {
				// The programs of the user's own home are out of reach.
				if filepath.IsAbs(dir) && !strings.HasPrefix(dir+"/", m.cfg.Home+"/") {
					path = append(path, dir)
				}
			}
		case strings.HasPrefix(name, "LC_") || slices.Contains(fenceKeeps, name) || slices.Contains(caNames, name):
			env = append(env, kv)
		}
	}
	if len(path) == 1 {
		path = strings.Split(servicePath(home), ":")
	}
	if bundle := hostCAs(); bundle != "" {
		for _, name := range caNames {
			env = append(env, name+"="+bundle)
		}
	}
	return append(env, "HOME="+home, "PATH="+strings.Join(path, ":"), gitSystem+"="+authorConfig(home),
		// Claude and Java do not read the usual variable.
		"TMPDIR="+tmp, "CLAUDE_CODE_TMPDIR="+tmp, "JAVA_TOOL_OPTIONS=-Djava.io.tmpdir="+tmp)
}
