package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/claude"
	"github.com/aslafy-z/hauth/internal/installer"
)

// Where a remote runs.
const (
	PlaceHost      = "host"
	PlaceContainer = "container"
)

// What an agent may do without asking.
const (
	AccessAsk  = "ask"  // the vendor's default: it asks on the phone
	AccessFull = "full" // no permission prompts at all
)

// containerfile is the default sandbox: a plain Debian where the agent can
// install what it needs. The CLIs are not in it; they live in the sandbox
// home, where their own updaters keep them current.
const containerfile = `FROM docker.io/library/debian:stable-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git openssh-client sudo \
    build-essential python3 python3-venv ripgrep jq less procps unzip xz-utils \
 && rm -rf /var/lib/apt/lists/* \
 && echo 'ALL ALL=(ALL:ALL) NOPASSWD: ALL' > /etc/sudoers.d/agent
`

func defaultImage() string {
	sum := sha256.Sum256([]byte(containerfile))
	return "localhost/hauth-sandbox:" + hex.EncodeToString(sum[:6])
}

func containerName(id string) string { return "hauth-" + id }

// sandboxHome is the home directory shared by this host's containers. It is
// separate from the user's own, so a sandboxed agent sees neither the host's
// logins nor its shell files. The agent can write anything there: hauth
// never reads or runs its content outside a container.
func (m *Manager) sandboxHome() string {
	return filepath.Join(m.cfg.Home, ".local", "share", "hauth", "sandbox")
}

// Podman reports why containers cannot run here, or nil. Docker is not an
// alternative: whoever can talk to its daemon is root on the host.
func (m *Manager) Podman() error {
	if _, err := exec.LookPath("podman"); err != nil {
		return errors.New("containers need Podman: sudo apt install podman")
	}
	return nil
}

// signedIn reports whether the sandbox home holds a Claude login.
func (m *Manager) signedIn() bool {
	_, err := os.Lstat(filepath.Join(m.sandboxHome(), ".claude", ".credentials.json"))
	return err == nil
}

// containerArgs are the podman flags shared by the long-lived container and
// the short ones used to sign in. Paths are the same inside and outside, so
// git worktrees and messages make sense on both sides.
func (m *Manager) containerArgs(s Spec) []string {
	home := m.cfg.Home
	return []string{
		// Same user inside as outside, not root: files stay the user's, and
		// Claude refuses full access to root.
		"--userns=keep-id",
		"--hostname", "sandbox",
		"--pids-limit", "4096",
		"--env", "HOME=" + home,
		"--env", "PATH=" + servicePath(home),
		"--volume", m.sandboxHome() + ":" + home,
		"--volume", s.Dir + ":" + s.Dir,
		"--volume", m.cfg.Self + ":/usr/local/bin/hauth:ro",
		"--workdir", s.Dir,
	}
}

func (s Spec) image() string {
	if s.Image != "" {
		return s.Image
	}
	return defaultImage()
}

func (s Spec) serveArgs() []string {
	args := []string{"hauth", "remote", "serve", s.Harness, "--dir", s.Dir, "--name", s.Name, "--access", s.Access}
	if s.Repo != "" {
		args = append(args, "--repo", s.Repo)
	}
	return args
}

// runArgs is a one-off interactive container.
func (m *Manager) runArgs(s Spec, command ...string) []string {
	args := append([]string{"podman", "run", "--rm", "--interactive", "--tty"}, m.containerArgs(s)...)
	return append(append(args, s.image()), command...)
}

func (m *Manager) stream(ctx context.Context, out io.Writer, stdin string, name string, args ...string) error {
	if m.cfg.Stream != nil {
		return m.cfg.Stream(ctx, out, stdin, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return nil
}

// createContainer builds the default image when needed and (re)creates the
// remote's container. It is kept between restarts, so packages the agent
// installs stay until the remote is added again or removed.
func (m *Manager) createContainer(ctx context.Context, s Spec, out io.Writer) error {
	if err := os.MkdirAll(m.sandboxHome(), 0o700); err != nil {
		return err
	}
	if s.Image == "" {
		if err := m.stream(ctx, io.Discard, "", "podman", "image", "exists", s.image()); err != nil {
			fmt.Fprintln(out, "Building the sandbox image, once. This takes a few minutes.")
			if err := m.stream(ctx, out, containerfile, "podman", "build", "--tag", s.image(), "--file", "-"); err != nil {
				return err
			}
		}
	}
	args := append([]string{"create", "--replace", "--name", containerName(s.ID())}, m.containerArgs(s)...)
	args = append(append(args, s.image()), s.serveArgs()...)
	return m.stream(ctx, out, "", "podman", args...)
}

func (m *Manager) removeContainer(ctx context.Context, id string) error {
	return m.stream(ctx, io.Discard, "", "podman", "rm", "--force", "--ignore", "--time", "10", containerName(id))
}

// claudeArgs is the server command, the same on the host and in a container.
func claudeArgs(s Spec) []string {
	spawn := "same-dir"
	if hasCommit(s.Dir) {
		spawn = "worktree"
	}
	args := []string{"remote-control", "--name", s.Name, "--spawn", spawn}
	if s.Access == AccessFull {
		args = append(args, "--permission-mode", "bypassPermissions")
	}
	return args
}

// ensureCLI installs a CLI into the sandbox home on first use.
func (m *Manager) ensureCLI(ctx context.Context, name string, logf func(string, ...any)) (string, error) {
	if !installer.Installed(name) {
		if err := installer.Install(ctx, name, logf); err != nil {
			return "", err
		}
	}
	return m.lookPath(name)
}

// Serve is what a container runs: clone the repository if there is none yet,
// trust the folder, and run the vendor's server until it ends.
func (m *Manager) Serve(ctx context.Context, s Spec, out io.Writer, logf func(string, ...any)) error {
	if s.Harness != "claude" {
		return fmt.Errorf("%s cannot run in a container yet", s.Harness)
	}
	bin, err := m.ensureCLI(ctx, s.Harness, logf)
	if err != nil {
		return err
	}
	if err := clone(ctx, s, out); err != nil {
		return err
	}
	if err := claude.TrustProject(m.cfg.Home, s.Dir); err != nil {
		return err
	}
	return runAsInit(bin, append([]string{s.Harness}, claudeArgs(s)...))
}

// ServeLogin runs a CLI's own sign-in inside a container.
func (m *Manager) ServeLogin(ctx context.Context, name string, logf func(string, ...any)) error {
	am, ok := loginMethod(name)
	if !ok {
		return fmt.Errorf("%s has no login method", name)
	}
	bin, err := m.ensureCLI(ctx, name, logf)
	if err != nil {
		return err
	}
	if err := runAsInit(bin, am.Argv); err != nil {
		return err
	}
	if name == "gh" {
		// Lets git push and pull with the same login.
		return runAsInit(bin, []string{"gh", "auth", "setup-git"})
	}
	return nil
}

// Login returns the sign-in of a CLI (the remote's own, or gh) for the
// sandboxes, run inside a container so that nothing from the sandbox home
// executes on the host.
func (m *Manager) Login(id, name string) (adapter.Method, error) {
	s, err := m.known(id)
	if err != nil {
		return adapter.Method{}, err
	}
	if s.Place != PlaceContainer {
		return adapter.Method{}, fmt.Errorf("%s uses this host's own %s login", id, s.Harness)
	}
	if name == "" {
		name = s.Harness
	}
	am, ok := loginMethod(name)
	if !ok || (name != s.Harness && name != "gh") {
		return adapter.Method{}, fmt.Errorf("cannot sign in to %s in a sandbox", name)
	}
	am.Argv = m.runArgs(s, "hauth", "remote", "login-inside", name)
	am.Env = nil
	return am, nil
}

func loginMethod(harness string) (adapter.Method, bool) {
	ad, ok := adapter.Get(harness)
	if !ok || len(ad.Methods()) == 0 {
		return adapter.Method{}, false
	}
	return ad.Methods()[0], true
}

// Shell returns a terminal in the sandbox: inside the remote's container when
// it runs, otherwise in a temporary one with the same home and project.
func (m *Manager) Shell(ctx context.Context, id string) (adapter.Method, error) {
	s, err := m.known(id)
	if err != nil {
		return adapter.Method{}, err
	}
	if s.Place != PlaceContainer {
		return adapter.Method{}, fmt.Errorf("%s does not run in a container", id)
	}
	argv := m.runArgs(s, "bash")
	if out, err := m.systemctl(ctx, "show", "--property=ActiveState", "--value", unitName(id)); err == nil && strings.TrimSpace(out) == "active" {
		argv = []string{"podman", "exec", "--interactive", "--tty", containerName(id), "bash"}
	}
	return adapter.Method{ID: "shell", Title: "Terminal", Timeout: 2 * time.Hour, Argv: argv}, nil
}
