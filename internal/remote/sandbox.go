package remote

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/claude"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/installer"
)

// Where a remote runs.
const (
	PlaceHost      = "host"
	PlaceContainer = "container"
	PlaceMicroVM   = "microvm" // the same container, started with its own kernel
)

func (s Spec) sandboxed() bool { return s.Place == PlaceContainer || s.Place == PlaceMicroVM }

// Sandboxed reports whether the remote runs apart from the host.
func (r Remote) Sandboxed() bool { return r.Place != PlaceHost }

// SharesLogin reports whether the remote uses the login common to this
// host's sandboxes. One in a cluster has its own.
func (r Remote) SharesLogin() bool { return Spec{Place: r.Place}.apart() }

// What an agent may do without asking.
const (
	AccessAsk  = "ask"  // the vendor's default: it asks on the phone
	AccessFull = "full" // no permission prompts at all
)

// containerfile is the default sandbox: a plain Debian where the agent can
// install what it needs. The CLIs are not in it; they live in the sandbox
// home, where their own updaters keep them current. apt's own download user is
// off because it does not exist where the host maps few user IDs.
const containerfile = `FROM docker.io/library/debian:stable-slim
ENV LANG=C.UTF-8
RUN echo 'APT::Sandbox::User "root";' > /etc/apt/apt.conf.d/90hauth \
 && apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git openssh-client sudo \
    build-essential python3 python3-venv ripgrep jq less nano file procps zip unzip xz-utils \
 && rm -rf /var/lib/apt/lists/* \
 && echo 'ALL ALL=(ALL:ALL) NOPASSWD: ALL' > /etc/sudoers.d/agent
`

func defaultImage() string {
	sum := sha256.Sum256([]byte(containerfile))
	return imageName + ":" + hex.EncodeToString(sum[:6])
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
	if m.RunsAgents() {
		return errNeedsSystemd
	}
	if _, err := exec.LookPath("podman"); err != nil {
		return errors.New("containers need Podman: sudo apt install podman")
	}
	return nil
}

// MicroVM reports why micro-VMs cannot run here, or nil.
func (m *Manager) MicroVM() error {
	if err := m.Podman(); err != nil {
		return err
	}
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if errors.Is(err, os.ErrPermission) {
		return errors.New("micro-VMs need access to /dev/kvm: sudo chmod 666 /dev/kvm")
	}
	if err != nil {
		return errors.New("micro-VMs need /dev/kvm, absent here")
	}
	_ = kvm.Close()
	if _, err := exec.LookPath("krun"); err != nil {
		return errors.New("micro-VMs need krun (Fedora: crun-krun, Arch: krun)")
	}
	return nil
}

// podman starts a podman command line with the runtime the place needs.
func (s Spec) podman(args ...string) []string {
	if s.Place == PlaceMicroVM {
		return append([]string{"podman", "--runtime", "krun"}, args...)
	}
	return append([]string{"podman"}, args...)
}

// vmSize gives a micro-VM half of the host's memory, within reason. The
// memory is only taken from the host as the micro-VM touches it.
func vmSize() (mib, cpus int) {
	mib = 2048
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		var kb int
		if _, err := fmt.Sscanf(string(data), "MemTotal: %d kB", &kb); err == nil {
			mib = min(max(kb/1024/2, 1024), 8192)
		}
	}
	return mib, min(runtime.NumCPU(), 16)
}

// loginNote is what a sandbox tells the host about its Claude login. Only the
// vendor's CLI in there knows when the login ends.
type loginNote struct {
	SignedOut bool      `json:"signed_out,omitempty"`
	EndsAt    time.Time `json:"ends_at,omitzero"`
}

func loginNotePath(home string) string {
	return filepath.Join(home, ".local", "share", "hauth", "claude-login.json")
}

// noteLogin records the login's state from inside a sandbox.
func (m *Manager) noteLogin(ctx context.Context) error {
	ad, ok := adapter.Get("claude")
	if !ok {
		return nil
	}
	st, err := ad.Probe(ctx, true)
	if err != nil {
		return err
	}
	data, err := json.Marshal(loginNote{SignedOut: st.Valid == adapter.ValidityInvalid, EndsAt: st.LoginEndsAt})
	if err != nil {
		return err
	}
	path := loginNotePath(m.cfg.Home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return common.WriteFile(path, data, 0o600)
}

// sandboxLogin reports whether the sandbox home holds a Claude login that
// still works, and when it ends if known.
func (m *Manager) sandboxLogin() (signedIn bool, endsAt time.Time) {
	home := m.sandboxHome()
	if _, err := os.Lstat(filepath.Join(home, ".claude", ".credentials.json")); err != nil {
		return false, time.Time{}
	}
	var note loginNote
	if data, err := readSmall(loginNotePath(home)); err != nil || json.Unmarshal(data, &note) != nil {
		return true, time.Time{}
	}
	expired := !note.EndsAt.IsZero() && time.Now().After(note.EndsAt)
	return !note.SignedOut && !expired, note.EndsAt
}

// SharedLogins are the logins all sandboxes of this host have in common.
type SharedLogins struct {
	Claude       bool      `json:"claude"`
	ClaudeEndsAt time.Time `json:"claude_ends_at,omitzero"`
	Sites        []Site    `json:"sites"`
}

// SharedLogins tells which ones are there.
func (m *Manager) SharedLogins() SharedLogins {
	l := SharedLogins{Sites: sitesIn(m.sandboxHome())}
	l.Claude, l.ClaudeEndsAt = m.sandboxLogin()
	return l
}

// readSmall reads a file that a sandbox may have replaced by anything.
func readSmall(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return io.ReadAll(io.LimitReader(f, 64<<10))
}

// containerArgs are the podman flags shared by the long-lived container and
// the short ones used to sign in. Paths are the same inside and outside, so
// git worktrees and messages make sense on both sides.
func (m *Manager) containerArgs(s Spec) []string {
	home := m.cfg.Home
	args := []string{
		// Same user inside as outside, not root: files stay the user's, and
		// Claude refuses full access to root.
		"--userns=keep-id",
		"--hostname", "sandbox",
		"--pids-limit", "4096",
		// The project keeps its own SELinux label, which a confined container
		// could not read. User namespaces still separate it from the host.
		"--security-opt", "label=disable",
		"--env", "HOME=" + home,
		"--env", "PATH=" + servicePath(home),
		"--env", gitSystem + "=" + authorConfig(home),
		"--volume", m.sandboxHome() + ":" + home,
		"--volume", s.Dir + ":" + s.Dir,
		"--volume", m.cfg.Self + ":" + sandboxSelf + ":ro",
		"--workdir", s.Dir,
	}
	if bundle := hostCAs(); bundle != "" {
		args = append(args, "--volume", bundle+":"+sandboxCAs+":ro")
		for _, name := range caNames {
			args = append(args, "--env", name+"="+sandboxCAs)
		}
	}
	if s.StartsAgents {
		// The folder, not the socket: hauth makes a new one when it restarts.
		args = append(args, "--volume", m.DoorDir(s.ID())+":"+doorMount+":ro")
	}
	if s.Place == PlaceMicroVM {
		mib, cpus := vmSize()
		args = append(args, "--annotation", "krun.ram_mib="+strconv.Itoa(mib),
			"--annotation", "krun.cpus="+strconv.Itoa(cpus),
			// The micro-VM reaches files with the rights of the process that
			// runs it: as the plain user, sudo inside could not even read its
			// own configuration. asUser steps down again.
			"--user", "0:0")
	}
	return args
}

// caNames are the variables that tell programs which authorities to trust.
var caNames = []string{"SSL_CERT_FILE", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

// sandboxCAs is where a sandbox finds the authorities of the host. The image's
// own list stays in place: its packages must be able to replace it.
const sandboxCAs = "/etc/ssl/hauth-host-cas.crt"

// Where distributions keep the authorities an administrator added, and all
// those the host trusts.
var (
	addedCAs = []string{
		"/usr/local/share/ca-certificates/*.crt",
		"/usr/local/share/ca-certificates/*/*.crt",
		"/etc/pki/ca-trust/source/anchors/*",
		"/etc/ca-certificates/trust-source/anchors/*",
	}
	allCAs = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt"}
)

// hostCAs returns the authorities this host trusts when some were added to it,
// such as a company's own: its GitLab would be refused in a sandbox otherwise.
func hostCAs() string {
	for _, added := range addedCAs {
		if found, _ := filepath.Glob(added); len(found) == 0 {
			continue
		}
		for _, bundle := range allCAs {
			if info, err := os.Stat(bundle); err == nil && info.Mode().IsRegular() {
				return bundle
			}
		}
	}
	return ""
}

// asUser is the command line that runs argv as the sandbox's normal user.
func (s Spec) asUser(argv []string) []string {
	if s.Place != PlaceMicroVM {
		return argv
	}
	return append([]string{"setpriv", "--reuid", strconv.Itoa(os.Getuid()),
		"--regid", strconv.Itoa(os.Getgid()), "--clear-groups"}, argv...)
}

func (s Spec) image() string {
	if s.Image != "" {
		return s.Image
	}
	return defaultImage()
}

func (s Spec) serveArgs() []string {
	args := []string{"hauth", "remote", "serve", s.Harness, "--dir", s.Dir, "--name", s.Name, "--access", s.Access}
	if s.Repo != "" && s.Place == PlaceKubernetes {
		args = append(args, "--repo", s.Repo)
	}
	if s.StartsAgents {
		args = append(args, "--can-start-agents")
	}
	return args
}

// toolImage is the image the remote's container was made from. After an update
// of hauth it may differ from the one a new container would get.
func (m *Manager) toolImage(s Spec) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, _, code, err := m.cfg.Runner(ctx, "podman", "container", "inspect", "--format", "{{.Image}}", containerName(s.ID()))
	if id := strings.TrimSpace(out); err == nil && code == 0 && imageID.MatchString(id) {
		return id
	}
	return s.image()
}

var imageID = regexp.MustCompile(`^(sha256:)?[0-9a-f]{64}$`)

// runArgs is a one-off interactive container.
func (m *Manager) runArgs(s Spec, command ...string) []string {
	args := append(s.podman("run", "--rm", "--interactive", "--tty",
		"--name", containerName(s.ID())+toolInfix+rand.Text()[:8]), m.containerArgs(s)...)
	return append(append(args, m.toolImage(s)), s.asUser(command)...)
}

// stream runs a command and copies its output to out. With io.Discard, the
// last lines go into the error, which is then all anyone sees.
func (m *Manager) stream(ctx context.Context, out io.Writer, stdin string, name string, args ...string) error {
	if m.cfg.Stream != nil {
		return m.cfg.Stream(ctx, out, stdin, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	said := &tail{}
	if out == io.Discard {
		out = said
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		if last := said.String(); last != "" {
			return fmt.Errorf("%s: %s (%w)", filepath.Base(name), last, err)
		}
		return fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return nil
}

// tail keeps the end of what is written to it.
type tail struct{ data []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if extra := len(t.data) - 2048; extra > 0 {
		t.data = append(t.data[:0], t.data[extra:]...)
	}
	return len(p), nil
}

// String is the last three lines, on one.
func (t *tail) String() string {
	var lines []string
	for line := range strings.Lines(string(t.data)) {
		if line = strings.TrimSpace(printable(line)); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines[max(0, len(lines)-3):], " ")
}

// ensureImage builds hauth's image, or downloads the one asked for, when it is
// not here yet.
func (m *Manager) ensureImage(ctx context.Context, s Spec, out io.Writer) error {
	if m.stream(ctx, io.Discard, "", "podman", "image", "exists", s.image()) == nil {
		return nil
	}
	// Agents started together need the same image: the first one gets it, the
	// others wait.
	unlock, err := m.lockFile(ctx, "image.lock")
	if err != nil {
		return err
	}
	defer unlock()
	if m.stream(ctx, io.Discard, "", "podman", "image", "exists", s.image()) == nil {
		return nil
	}
	if s.Image != "" {
		return m.stream(ctx, out, "", "podman", "pull", s.Image)
	}
	fmt.Fprintln(out, "Building the sandbox image, once. This takes a few minutes.")
	if err := m.stream(ctx, out, containerfile, "podman", "build", "--tag", s.image(), "--file", "-"); err != nil {
		return err
	}
	return nil
}

var ownImage = regexp.MustCompile(`^` + regexp.QuoteMeta(imageName) + `:[0-9a-f]{12}$`)

// removeOldImages frees the space of the images earlier versions of hauth
// built. Podman keeps those that a container still uses.
func (m *Manager) removeOldImages(ctx context.Context) {
	out, _, code, err := m.cfg.Runner(ctx, "podman", "images", "--filter", "reference="+imageName, "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil || code != 0 {
		return
	}
	for name := range strings.FieldsSeq(out) {
		if ownImage.MatchString(name) && name != defaultImage() {
			_ = m.stream(ctx, io.Discard, "", "podman", "image", "rm", name)
		}
	}
}

const imageName = "localhost/hauth-sandbox"

// EnsureContainer makes a remote's container match its record: again if
// something removed it, as `podman system prune` does, or if a change was cut
// short between the two. Its service runs it before each start.
func (m *Manager) EnsureContainer(ctx context.Context, id string, out io.Writer) error {
	s, err := m.known(id)
	if err != nil || !s.sandboxed() {
		return err
	}
	if m.hasContainer(ctx, s) {
		return nil
	}
	if err := m.ensureImage(ctx, s, out); err != nil {
		return err
	}
	unlock, err := m.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if s, err = m.known(id); err != nil || !s.sandboxed() || m.hasContainer(ctx, s) {
		return err
	}
	return m.createContainer(ctx, s, out)
}

const (
	specLabel   = "io.hauth.spec"
	sandboxSelf = "/usr/local/bin/hauth"
)

func (s Spec) sum() string {
	sum := sha256.Sum256([]byte(s.record()))
	return hex.EncodeToString(sum[:])
}

// hasContainer reports whether the container of exactly this remote exists,
// with the hauth of this host in it: one made for a binary that has moved
// since cannot start.
func (m *Manager) hasContainer(ctx context.Context, s Spec) bool {
	out, _, code, err := m.cfg.Runner(ctx, "podman", "container", "inspect",
		"--format", `{{index .Config.Labels "`+specLabel+`"}}{{range .Mounts}}{{if eq .Destination "`+sandboxSelf+`"}} {{.Source}}{{end}}{{end}}`,
		containerName(s.ID()))
	return err == nil && code == 0 && strings.TrimSpace(out) == s.sum()+" "+m.cfg.Self
}

// createContainer (re)creates the remote's container. It is kept between
// restarts, so packages the agent installs stay until the remote is added
// again or removed.
func (m *Manager) createContainer(ctx context.Context, s Spec, out io.Writer) error {
	if err := os.MkdirAll(m.sandboxHome(), 0o700); err != nil {
		return err
	}
	if s.StartsAgents {
		if err := os.MkdirAll(m.DoorDir(s.ID()), 0o700); err != nil {
			return err
		}
	}
	args := append(s.podman("create", "--replace", "--label", specLabel+"="+s.sum(), "--name", containerName(s.ID())), m.containerArgs(s)...)
	args = append(append(args, s.image()), s.asUser(s.serveArgs())...)
	if err := m.stream(ctx, out, "", args[0], args[1:]...); err != nil {
		return err
	}
	m.removeOldImages(ctx) // the container before may have been the last to need one
	return nil
}

// toolInfix marks the temporary containers of sign-ins and terminals. What
// follows it is in capitals, which no remote's own container has.
const toolInfix = "-tool-"

const toolPattern = "^hauth-.*" + toolInfix + "[A-Z2-7]{8}$"

var toolName = regexp.MustCompile(toolPattern)

// EndTool removes the temporary container behind a method, if it has one. It
// outlives its podman command when that is killed, as closing a terminal on
// the kiosk does.
func (m *Manager) EndTool(ctx context.Context, am adapter.Method) error {
	for _, a := range am.Argv {
		if toolName.MatchString(a) {
			return m.removeContainers(ctx, "0", a)
		}
	}
	return nil
}

// EndTools removes every temporary container left by an earlier kiosk.
func (m *Manager) EndTools(ctx context.Context) error {
	if m.Podman() != nil {
		return nil
	}
	out, _, _, err := m.cfg.Runner(ctx, "podman", "ps", "--all", "--filter", "name="+toolPattern, "--format", "{{.Names}}")
	if err != nil {
		return err
	}
	names := strings.Fields(out)
	if len(names) == 0 {
		return nil
	}
	return m.removeContainers(ctx, "0", names...)
}

func (m *Manager) removeContainer(ctx context.Context, id string) error {
	if _, err := exec.LookPath("podman"); err != nil && errors.Is(m.Systemd(ctx), ErrNoSystemd) {
		return nil // this home came from a server, the container did not
	}
	if err := m.removeContainers(ctx, "10", containerName(id)); err != nil {
		return err
	}
	m.removeOldImages(ctx)
	return nil
}

// removeContainers stops first because `podman rm` only takes a delay since
// Podman 4.
func (m *Manager) removeContainers(ctx context.Context, seconds string, names ...string) error {
	_ = m.stream(ctx, io.Discard, "", "podman", append([]string{"stop", "--ignore", "--time", seconds}, names...)...)
	return m.stream(ctx, io.Discard, "", "podman", append([]string{"rm", "--force", "--ignore"}, names...)...)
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
	if installer.Installed(name) {
		return m.lookPath(name)
	}
	// The sandboxes and their sign-ins share this home, and the vendors'
	// installers do not expect company.
	wait, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	unlock, err := m.lockFile(wait, installer.Lock)
	if err != nil {
		return "", err
	}
	defer unlock()
	if !installer.Installed(name) {
		if err := m.installer()(ctx, name, logf); err != nil {
			return "", err
		}
	}
	return m.lookPath(name)
}

// ServeAs is what a server is to its agent.
type ServeAs struct {
	Pod    bool // the one of a pod, which stays up and tries again when it ends
	Beside bool // one that connects a phone, next to the agent's own
}

// Serve is what a container or a fence runs: clone the repository if there is none yet,
// trust the folder, and run the vendor's server until it ends.
func (m *Manager) Serve(ctx context.Context, s Spec, as ServeAs, out io.Writer, logf func(string, ...any)) error {
	if as.Pod {
		return keepServing(ctx, out, func() error { return m.serve(ctx, s, as, out, logf) })
	}
	return m.serve(ctx, s, as, out, logf)
}

func (m *Manager) serve(ctx context.Context, s Spec, as ServeAs, out io.Writer, logf func(string, ...any)) error {
	if s.Harness != "claude" {
		return fmt.Errorf("%s cannot run in a container yet", s.Harness)
	}
	bin, err := m.ensureCLI(ctx, s.Harness, logf)
	if err != nil {
		return err
	}
	if s.needsClone() { // in a cluster; elsewhere the host did it
		staging, err := m.clone(ctx, s, out)
		if err != nil {
			return err
		}
		if err := settle(staging, s.Dir); err != nil {
			return err
		}
	}
	var tools []string
	if s.StartsAgents {
		tools = []string{"/usr/local/bin/hauth", "remote", "ask"}
	}
	if err := claude.PrepareRemote(m.cfg.Home, s.Dir, tools); err != nil {
		return err
	}
	if err := m.noteLogin(ctx); err != nil {
		logf("login end date: %v", err)
	}
	if err := UseAuthors(m.cfg.Home); err != nil {
		logf("who makes commits: %v", err)
	}
	if !as.Beside {
		following, stop := context.WithCancel(ctx)
		defer stop()
		go m.followAuthors(following)
	}
	if as.Pod {
		if err := os.WriteFile(servingFile, nil, 0o600); err == nil {
			defer func() { _ = os.Remove(servingFile) }()
		}
	}
	if !as.Beside {
		release, err := holdVersion(m.cfg.Home, s.ID(), bin, 5*time.Second)
		if err != nil {
			logf("an update of Claude can break this agent until it restarts: %v", err)
		}
		defer release()
	}
	return runAsInit(bin, append([]string{s.Harness}, claudeArgs(s)...), true)
}

// ServeLogin runs a CLI's own sign-in inside a container.
func (m *Manager) ServeLogin(ctx context.Context, to SignIn, logf func(string, ...any)) error {
	am, err := loginMethod(to)
	if err != nil {
		return err
	}
	name := to.CLI
	cli, err := m.ensureCLI(ctx, name, logf)
	if err != nil {
		return err
	}
	bin := cli
	if am.Argv[0] != name {
		if bin, err = exec.LookPath(am.Argv[0]); err != nil {
			return err
		}
	}
	for k, v := range am.Env {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	if err := runAsInit(bin, am.Argv, false); err != nil {
		return err
	}
	if name == "claude" {
		if err := m.noteLogin(ctx); err != nil {
			logf("login end date: %v", err)
		}
	}
	if name == "gh" {
		// Lets git push and pull with the same login.
		if err := runAsInit(cli, []string{"gh", "auth", "setup-git", "--hostname", am.Site}, false); err != nil {
			return err
		}
	}
	if isSiteCLI(name) {
		if _, err := m.SetAuthors(ctx); err != nil {
			logf("who makes commits: %v", err)
		}
	}
	return nil
}

// ServeLogout signs out of a CLI, or of one of its sites, inside a container.
func (m *Manager) ServeLogout(ctx context.Context, to SignIn, logf func(string, ...any)) error {
	ad, ok := adapter.Get(to.CLI)
	if !ok {
		return fmt.Errorf("unknown CLI %q", to.CLI)
	}
	if h, ok := ad.(adapter.Hosted); ok {
		if err := h.LogoutHost(ctx, to.Host); err != nil {
			return err
		}
		if _, err := m.SetAuthors(ctx); err != nil {
			logf("who makes commits: %v", err)
		}
		return nil
	}
	if err := ad.Logout(ctx, adapter.SourceFileExternal); err != nil {
		return err
	}
	return m.noteLogin(ctx)
}

// Login returns the sign-in of the remote's own CLI, or to a site, for the
// sandboxes, run inside a container so that nothing from the sandbox home
// executes on the host.
func (m *Manager) Login(id string, to SignIn) (adapter.Method, error) {
	s, err := m.loginIn(id, &to)
	if err != nil {
		return adapter.Method{}, err
	}
	am, err := loginMethod(to)
	if err != nil {
		return adapter.Method{}, err
	}
	argv := []string{"hauth", "remote", "login-inside", to.CLI, "--method", am.ID}
	if am.Site != "" {
		argv = append(argv, "--host", am.Site)
	}
	am = m.apart(s, am, argv...)
	am.Env = nil
	// The CLI comes from the home that sandboxes share, where any of them can
	// replace it: it does not get to choose where the owner types a password.
	am.Links = []string{"claude.ai", "claude.com", "anthropic.com"}
	if am.Site != "" {
		am.Links = []string{strings.ToLower(am.Site)}
	}
	return am, nil
}

// Logout returns the command that signs the sandboxes out of the remote's own
// CLI, or of a site. The vendor's CLI does it, inside, so that the login ends
// for the vendor too.
func (m *Manager) Logout(id string, to SignIn) (adapter.Method, error) {
	s, err := m.loginIn(id, &to)
	if err != nil {
		return adapter.Method{}, err
	}
	host := ""
	if isSiteCLI(to.CLI) {
		am, err := loginMethod(to) // for the site it means
		if err != nil {
			return adapter.Method{}, err
		}
		host = am.Site
	}
	// A pod can have a hauth that does not know this command. It shows its help
	// and succeeds, unless there is a flag.
	argv := []string{"hauth", "remote", "logout-inside", to.CLI, "--host=" + host}
	return m.apart(s, adapter.Method{ID: "logout", Title: "Sign out", Timeout: 2 * time.Minute}, argv...), nil
}

// NotLoggedOut says what to do when the command of Logout fails in a pod, whose
// hauth can be older than this one.
func (m *Manager) NotLoggedOut(id string, err error) error {
	if s, _ := m.known(id); s.Place == PlaceKubernetes {
		return fmt.Errorf("still signed in, %w: if its pod has an older hauth, add this agent again to renew it", err)
	}
	return err
}

// LoggedOut is for once the command of Logout has succeeded: the agents that
// had this login let go of it.
func (m *Manager) LoggedOut(ctx context.Context, id string, to SignIn) error {
	s, err := m.loginIn(id, &to)
	if err != nil || isSiteCLI(to.CLI) {
		return err
	}
	return m.DropLogin(ctx, func(r Remote) bool { return r.ID == id || s.apart() && r.SharesLogin() })
}

// loginIn is the agent through which the logins of sandboxes change, with the
// CLI that is meant.
func (m *Manager) loginIn(id string, to *SignIn) (Spec, error) {
	s, err := m.known(id)
	if err != nil {
		return s, err
	}
	if s.Place == PlaceHost {
		return s, fmt.Errorf("%s uses this host's own %s login", id, s.Harness)
	}
	to.CLI = cmp.Or(to.CLI, s.Harness)
	if to.CLI != s.Harness && !isSiteCLI(to.CLI) {
		return s, fmt.Errorf("%s has no sign-in for sandboxes", to.CLI)
	}
	return s, nil
}

// apart has a method run a command where the agent works.
func (m *Manager) apart(s Spec, am adapter.Method, argv ...string) adapter.Method {
	switch s.Place {
	case PlaceKubernetes:
		am.Argv = s.kubeTool(argv...)
	case PlaceFence:
		am = m.fenceMethod(am, s.ID(), argv...)
	default:
		am.Argv = m.runArgs(s, argv...)
	}
	return am
}

func loginMethod(to SignIn) (adapter.Method, error) {
	ad, ok := adapter.Get(to.CLI)
	if !ok {
		return adapter.Method{}, fmt.Errorf("unknown CLI %q", to.CLI)
	}
	return adapter.FindMethod(ad, to.Host, to.Method)
}

// Shell returns a terminal in the sandbox: inside the remote's container when
// it runs, otherwise in a temporary one with the same home and project.
func (m *Manager) Shell(ctx context.Context, id string) (adapter.Method, error) {
	s, err := m.known(id)
	if err != nil {
		return adapter.Method{}, err
	}
	if s.Place == PlaceKubernetes {
		am := s.kubeMethod("shell", "Terminal", 2*time.Hour,
			"bash", "-c", `cd "$0" 2>/dev/null; exec bash`, s.Dir)
		am.Idle = true
		return am, nil
	}
	if s.Place == PlaceFence {
		shell := "bash"
		if _, err := exec.LookPath(shell); err != nil {
			shell = "sh"
		}
		return m.fenceMethod(adapter.Method{ID: "shell", Title: "Terminal", Timeout: 2 * time.Hour, Idle: true}, id, shell), nil
	}
	if !s.sandboxed() {
		return adapter.Method{}, fmt.Errorf("%s does not run in a sandbox", id)
	}
	argv := m.runArgs(s, "bash")
	// Nothing can enter a running micro-VM: its terminal is always a new one.
	if s.Place == PlaceMicroVM {
		return adapter.Method{ID: "shell", Title: "Terminal", Timeout: 2 * time.Hour, Idle: true, Argv: argv}, nil
	}
	if m.active(ctx, id) {
		argv = []string{"podman", "exec", "--interactive", "--tty", containerName(id), "bash"}
	}
	return adapter.Method{ID: "shell", Title: "Terminal", Timeout: 2 * time.Hour, Idle: true, Argv: argv}, nil
}

// active reports whether an agent's service is up.
func (m *Manager) active(ctx context.Context, id string) bool {
	s, err := m.services(ctx)
	if err != nil {
		return false
	}
	states, err := s.show(ctx, []string{id})
	return err == nil && states[id].Active == "active"
}
