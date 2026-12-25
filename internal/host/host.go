// Package host installs hauth on a plain Linux machine (a VPS, a home
// server) and checks that the machine can keep it running.
package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/installer"
	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/version"
)

const (
	agentUnit = "hauth.service"
	// LoginWarning is how long before a login ends hauth starts to say so.
	LoginWarning = 5 * 24 * time.Hour
)

// Config wires a Host.
type Config struct {
	Home    string
	Self    string
	UID     int
	Remotes *remote.Manager
	Runner  common.Runner
	MemInfo string // path of /proc/meminfo, overridden in tests
	Root    string // prefix of absolute paths, for tests
	OS      string // runtime.GOOS, replaced in tests
	// FreeBytes is the space left where a path is; replaced in tests.
	FreeBytes func(path string) (uint64, error)
	// Stream runs a command with its output going to out; replaced in tests.
	Stream func(ctx context.Context, out io.Writer, name string, args ...string) error
}

// Host is the machine hauth runs on.
type Host struct{ cfg Config }

// New builds a Host.
func New(cfg Config) *Host {
	if cfg.Runner == nil {
		cfg.Runner = common.ExecRunner
	}
	if cfg.MemInfo == "" {
		cfg.MemInfo = "/proc/meminfo"
	}
	if cfg.OS == "" {
		cfg.OS = runtime.GOOS
	}
	return &Host{cfg: cfg}
}

func (h *Host) run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, stderr, code, err := h.cfg.Runner(ctx, name, args...)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if code != 0 {
		return "", fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

func (h *Host) unitPath() string {
	return filepath.Join(h.cfg.Home, ".config", "systemd", "user", agentUnit)
}

// Setup installs and starts the kiosk service and returns what to tell the
// user. It only opens the page to the network, with a key, when listen says so.
func (h *Host) Setup(ctx context.Context, owner, listen, checkUpdates string) ([]string, error) {
	if h.cfg.UID == 0 && h.mac() {
		return nil, errors.New("run this as yourself, without sudo")
	}
	if h.cfg.UID == 0 {
		return nil, errors.New("run this as the user the agents will run as, or let root prepare one: hauth setup --as agent")
	}
	if strings.ContainsAny(owner, " \t\r\n\"\\") {
		return nil, fmt.Errorf("%q is not a Tailscale login", owner)
	}
	if h.mac() {
		if err := h.checkMac(ctx); err != nil {
			return nil, err
		}
	} else if err := h.cfg.Remotes.Systemd(ctx); errors.Is(err, remote.ErrUnavailable) {
		return nil, fmt.Errorf("%w\nopen a session of this user (over SSH, or with sudo -iu) and try again", err)
	} else if err != nil {
		return nil, fmt.Errorf("%w\nthere is nothing to set up: have `hauth agent` started with the container or the session", err)
	}
	owner, listen, open, err := h.access(owner, listen)
	if err != nil {
		return nil, err
	}
	key := ""
	if open {
		key, _, err = kiosk.EnsureKey(kiosk.KeyFile(h.cfg.Home))
	} else if owner == "" {
		// A key made before still counts: a proxy may show the page.
		if key, err = kiosk.ReadKey(kiosk.KeyFile(h.cfg.Home)); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("access key of the page: %w", err)
	}
	env := []string{"HAUTH_LISTEN=" + listen}
	switch {
	case open:
	case owner != "":
		env = append(env, "HAUTH_OWNER="+owner)
	default:
		env = append(env, "HAUTH_LOCAL_ONLY=true")
	}
	if cmp.Or(checkUpdates, h.setting("HAUTH_CHECK_UPDATES")) == "false" {
		env = append(env, "HAUTH_CHECK_UPDATES=false")
	}
	var notes []string
	if h.mac() {
		if err := h.startOnMac(ctx, env); err != nil {
			return nil, err
		}
		notes = []string{"ok    the page runs on http://" + listen, "ok    it starts when you log in to this Mac"}
	} else if notes, err = h.startService(ctx, listen, env); err != nil {
		return nil, err
	}
	if open {
		if ip := public(ctx, listen); ip != "" {
			notes = append(notes, "warn  "+ip+" is a public address: "+publicPage)
		}
		return append(notes, "todo  open it from another device: "+kiosk.Link(listen, h.Address(ctx), key), "next  hauth doctor"), nil
	}
	host, port, _ := net.SplitHostPort(listen)
	if _, err := exec.LookPath("tailscale"); err == nil && owner != "" {
		notes = append(notes, "todo  open it to your own devices: sudo tailscale serve --bg "+port)
	} else {
		if owner == "" {
			notes = append(notes, "note  to reach it through Tailscale, first run: hauth setup --owner <your Tailscale login>")
		}
		page := "http://localhost:" + port
		if key != "" {
			page = kiosk.Link("localhost:"+port, "", key)
			notes = append(notes, "note  it still asks for its access key; to do without, delete "+kiosk.KeyFile(h.cfg.Home))
		}
		if h.mac() {
			return append(notes, "todo  open it: "+page, "next  hauth doctor"), nil
		}
		notes = append(notes, fmt.Sprintf("todo  open it from your computer: ssh -L %s:%s <this host>, then %s", port, net.JoinHostPort(host, port), page))
	}
	return append(notes, "next  hauth doctor"), nil
}

// startService has systemd run the page now and at each boot.
func (h *Host) startService(ctx context.Context, listen string, env []string) ([]string, error) {
	if err := os.MkdirAll(filepath.Dir(h.unitPath()), 0o755); err != nil {
		return nil, err
	}
	if err := common.WriteFile(h.unitPath(), []byte(remote.AgentUnit(h.cfg.Home, h.cfg.Self, env...)), 0o644); err != nil {
		return nil, err
	}
	if err := h.cfg.Remotes.Refresh(ctx); err != nil {
		return nil, err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", agentUnit}} {
		if _, err := h.run(ctx, "systemctl", append([]string{"--user"}, args...)...); err != nil {
			return nil, err
		}
	}
	if _, err := h.run(ctx, "systemctl", "--user", "restart", agentUnit); err != nil {
		if why := h.pageError(ctx); why != "" {
			err = errors.New(why)
		}
		return nil, fmt.Errorf("the page does not start: %w", err)
	}
	notes := []string{"ok    the page runs on http://" + listen + " and starts with this service: " + agentUnit}
	if !h.lingering(ctx) {
		_, _ = h.run(ctx, "loginctl", "enable-linger")
	}
	if h.lingering(ctx) {
		return append(notes, "ok    it starts at boot, without anyone logged in"), nil
	}
	return append(notes, "todo  let it start at boot: sudo loginctl enable-linger "+h.user()), nil
}

// pageLog is the end of what the page printed.
func (h *Host) pageLog(ctx context.Context) (string, error) {
	if h.mac() {
		data, err := os.ReadFile(h.macLog())
		lines := strings.Split(string(data), "\n")
		return strings.Join(lines[max(0, len(lines)-20):], "\n"), err
	}
	return h.run(ctx, "journalctl", "--user", "--quiet", "--no-pager", "--output=cat", "--lines=20", "_SYSTEMD_USER_UNIT="+agentUnit, "_TRANSPORT=stdout")
}

// pageError is what the page said when it last failed, if its log can be read.
func (h *Host) pageError(ctx context.Context) string {
	out, err := h.pageLog(ctx)
	if err != nil {
		return ""
	}
	lines := strings.Split(out, "\n")
	for _, line := range slices.Backward(lines) {
		if why, ok := strings.CutPrefix(line, "error: "); ok {
			if strings.HasSuffix(why, syscall.EADDRINUSE.Error()) {
				why += ". Another program has that port, take another one: hauth setup --listen 127.0.0.1:43118"
			}
			return why
		}
	}
	return ""
}

func (h *Host) user() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	uid := strconv.Itoa(h.cfg.UID)
	if u, err := user.LookupId(uid); err == nil {
		return u.Username // `docker exec` and `podman exec` set no USER
	}
	return uid
}

func (h *Host) lingering(ctx context.Context) bool {
	out, err := h.run(ctx, "loginctl", "show-user", strconv.Itoa(h.cfg.UID), "--property=Linger")
	return err == nil && out == "Linger=yes"
}

// access settles who may open the page. What is not given stays as it was, but
// an owner and an address other devices reach replace each other: the page
// checks a Tailscale login or a key. The owner "none" drops the one there was.
func (h *Host) access(owner, listen string) (string, string, bool, error) {
	saved, kept := h.Listen(), h.Owner()
	if owner == "none" {
		owner, kept = "", ""
	}
	if listen == "" {
		listen = saved
		if local, err := kiosk.IsLoopback(saved); owner != "" && (err != nil || !local) {
			listen = kiosk.DefaultListen
		}
	} else if strings.ContainsAny(listen, " \t\r\n\"\\") {
		return "", "", false, fmt.Errorf("%q is not an address and port", listen)
	}
	local, err := kiosk.IsLoopback(listen)
	if _, port, splitErr := net.SplitHostPort(listen); err == nil && splitErr == nil {
		if n, portErr := strconv.ParseUint(port, 10, 16); portErr != nil || n == 0 {
			err = fmt.Errorf("%q is not a port", port)
		}
	}
	switch {
	case err != nil:
		return "", "", false, err
	case !local && owner != "":
		return "", "", false, errors.New("--owner is for a page that `tailscale serve` shows, --listen for one that takes a key: give one of them")
	case !local:
		return "", listen, true, nil
	case owner == "":
		owner = kept
	}
	return owner, listen, false, nil
}

// Listen is the address the service listens at.
func (h *Host) Listen() string {
	if v := h.setting("HAUTH_LISTEN"); v != "" {
		return v
	}
	return kiosk.DefaultListen
}

// Address is what other devices call this host. In a container only its
// owner knows.
func (h *Host) Address(ctx context.Context) string {
	if !h.mac() && h.cfg.Remotes.Systemd(ctx) != nil {
		return "localhost"
	}
	// Nothing is sent: this only picks the address of the way out.
	conn, err := net.Dial("udp", "192.0.2.1:9")
	if err != nil {
		conn, err = net.Dial("udp", "[2001:db8::1]:9")
	}
	if err != nil {
		return "localhost"
	}
	defer func() { _ = conn.Close() }()
	host, _, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil {
		return "localhost"
	}
	return host
}

const publicPage = "anyone can reach the page there, and it is plain http. Prefer 127.0.0.1 with SSH, Tailscale or a proxy that has https"

// public returns the public address that a page can be reached at, if there is
// one that this host knows about.
func public(ctx context.Context, listen string) string {
	host, _, _ := net.SplitHostPort(listen)
	var addrs []string
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		own, _ := net.InterfaceAddrs()
		for _, a := range own {
			if n, ok := a.(*net.IPNet); ok {
				addrs = append(addrs, n.IP.String())
			}
		}
	} else if ip != nil {
		addrs = []string{host}
	} else {
		addrs, _ = net.DefaultResolver.LookupHost(ctx, host)
	}
	if i := slices.IndexFunc(addrs, isPublic); i >= 0 {
		return addrs[i]
	}
	return ""
}

func isPublic(host string) bool {
	ip := net.ParseIP(host)
	// Tailscale and carriers use the range shared behind a NAT.
	_, shared, _ := net.ParseCIDR("100.64.0.0/10")
	return ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() && !shared.Contains(ip)
}

// Owner is the Tailscale login that the service lets in, if any.
func (h *Host) Owner() string { return h.setting("HAUTH_OWNER") }

// setting reads a variable of the service that Setup wrote.
func (h *Host) setting(name string) string {
	if h.mac() {
		return h.macSetting(name)
	}
	data, err := os.ReadFile(h.unitPath())
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), `Environment="`+name+"="); ok {
			return strings.ReplaceAll(strings.TrimSuffix(v, `"`), "%%", "%")
		}
	}
	return ""
}

// Level grades a check.
type Level string

const (
	OK   Level = "ok"
	Warn Level = "warn"
	Fail Level = "FAIL"
)

// Check is one line of `hauth doctor`.
type Check struct {
	Level  Level
	Name   string
	Detail string
	Fix    string
}

// Doctor checks everything a host needs to stay reachable.
func (h *Host) Doctor(ctx context.Context) []Check {
	var out []Check
	add := func(l Level, name, detail, fix string) { out = append(out, Check{l, name, detail, fix}) }

	if h.cfg.UID == 0 {
		add(Fail, "user", "this is root; hauth runs as the agents' own user",
			"sudo -iu agent hauth doctor, or to create that user: hauth setup --as agent")
		return out
	}
	add(OK, "hauth", version.Version, "")
	err := h.cfg.Remotes.Systemd(ctx)
	alone := errors.Is(err, remote.ErrNoSystemd)
	served := !alone // by a service, whose settings say who may open the page
	switch {
	case h.mac():
		served = h.loaded(ctx)
		if err != nil && !alone {
			if why := h.pageError(ctx); served && why != "" {
				add(Fail, "page", "not running: "+why, "hauth setup")
			} else {
				add(Fail, "page", "not running", "hauth setup")
			}
			return out
		}
		if served {
			add(OK, "page", "running on "+h.Listen(), "")
			add(OK, "login", "hauth starts when you log in to this Mac", "")
		} else {
			add(OK, "page", "running, with `hauth agent`", "")
			add(Warn, "login", "hauth does not start by itself", "stop `hauth agent`, then: hauth setup")
		}
	case alone:
		add(OK, "services", "no systemd here: `hauth agent` is running and keeps the agents up", "")
	case errors.Is(err, remote.ErrUnavailable):
		add(Fail, "systemd", err.Error(), "open a session of this user: over SSH, or sudo -iu "+h.user())
		return out
	case err != nil:
		add(Fail, "services", err.Error(), "hauth agent")
		return out
	default:
		add(OK, "systemd", "user services available", "")
		if h.lingering(ctx) {
			add(OK, "boot", "services start without a login", "")
		} else {
			add(Fail, "boot", "services stop when you log out", "sudo loginctl enable-linger "+h.user())
		}
		if _, err := h.run(ctx, "systemctl", "--user", "is-active", agentUnit); err != nil {
			problem := "not running"
			if why := h.pageError(ctx); why != "" {
				problem += ": " + why
			}
			add(Fail, "page", problem, "hauth setup")
		} else {
			add(OK, "page", "running on "+h.Listen(), "")
		}
	}
	keyed := false
	if h.Owner() == "" {
		local, listenErr := kiosk.IsLoopback(h.Listen())
		elsewhere := listenErr == nil && !local && served
		switch _, err := kiosk.ReadKey(kiosk.KeyFile(h.cfg.Home)); {
		case err == nil:
			keyed = true
			add(OK, "access", "with a key: `hauth link` prints the link", "")
		case elsewhere || !errors.Is(err, fs.ErrNotExist):
			keyed = true
			add(Fail, "access", "the page stays closed, its key cannot be read: "+err.Error(), "hauth link --new")
		}
		if ip := public(ctx, h.Listen()); elsewhere && ip != "" {
			add(Warn, "access", ip+" is a public address: "+publicPage, "hauth setup --listen "+kiosk.DefaultListen)
		}
	}
	if o := h.Owner(); o != "" {
		add(OK, "access", "through Tailscale, only "+o, "")
		if h.actsAsUser(ctx) {
			add(Warn, "tailscale", "this server is on your tailnet as you: its agents could open the hauth page of your other servers",
				"give this server a tag: https://tailscale.com/kb/1068/tags")
		}
	} else if _, err := exec.LookPath("tailscale"); err == nil && !keyed && served {
		add(Warn, "access", "no owner set: the page refuses what comes through `tailscale serve`", "hauth setup --owner <your Tailscale login>")
	}
	if c, ok := h.memory(); ok {
		out = append(out, c)
	}
	if c, ok := h.disk(); ok {
		out = append(out, c)
	}
	if h.cfg.Remotes.Unkept() {
		add(Warn, "volume", "sign-ins, agents and projects are lost with this container", "run it with a volume: -v hauth:"+h.cfg.Home)
	}
	if missing, err := missingPackages(ctx, h.cfg.Runner, os.Getenv(PackagesEnv)); err != nil {
		add(Warn, "packages", err.Error(), "change "+PackagesEnv)
	} else if len(missing) > 0 {
		add(Warn, "packages", "not installed: "+strings.Join(missing, " "), "read the log of hauth: it may still be busy. To try again, restart it")
	}

	author, own := h.cfg.Remotes.Author(ctx, ""), h.cfg.Remotes.OwnAuthor(ctx)
	sites := h.cfg.Remotes.Sites()
	const tell = "git config --global user.name <yours>, and user.email"
	switch {
	case author != "":
		add(OK, "git", "commits as "+author, "")
	case own["user.useconfigonly"] != "":
		add(OK, "git", "your settings ask for a name in each repository", "")
	case len(own) > 0:
		add(Warn, "git", "agents cannot commit: git has only your "+map[bool]string{true: "name", false: "address"}[own["user.name"] != ""], tell)
	case len(sites) == 0:
		add(Warn, "git", "agents cannot commit: git does not know who you are", "sign in to GitHub or GitLab from the page, or: "+tell)
	}
	for _, s := range sites {
		if len(own) > 0 {
			break
		}
		switch there := h.cfg.Remotes.Author(ctx, s.Host); there {
		case "":
			add(Warn, "git", "agents cannot commit in repositories of "+s.Host+": hauth has no name for them", "hauth asks "+s.Host+" again by itself; or: "+tell)
		case author:
		default:
			add(OK, "git", "on "+s.Host+", commits as "+there, "")
		}
	}

	remotes, err := h.cfg.Remotes.List(ctx)
	if err != nil {
		add(Fail, "remotes", err.Error(), "")
	}
	if alone {
		if err := h.cfg.Remotes.Fence(); err != nil {
			add(OK, "sandboxes", "none here, agents see all that this user can: "+err.Error(), "")
		} else {
			add(OK, "sandboxes", "the kernel can keep agents to their project", "")
		}
	} else if err := h.cfg.Remotes.Podman(); err != nil {
		add(Warn, "sandboxes", err.Error(), "")
	} else if free, ok := h.mapsUsers(); !ok {
		add(Fail, "sandboxes", "Podman has no user IDs to give to containers",
			fmt.Sprintf("sudo usermod --add-subuids %[1]d-%[2]d --add-subgids %[1]d-%[2]d %[3]s && podman system migrate", free, free+65535, h.user()))
	} else if err := h.cfg.Remotes.MicroVM(); err != nil {
		add(OK, "sandboxes", "containers; "+err.Error(), "")
	} else {
		add(OK, "sandboxes", "containers and micro-VMs", "")
	}

	used, sandboxWarned := map[string]bool{}, false // one login for all sandboxes
	for _, r := range remotes {
		// opencode runs with any provider key, or none.
		if !r.Sandboxed() {
			used[r.Harness] = r.Harness != "opencode"
		}
		if r.ReadOnly != "" {
			add(Warn, "agent "+r.ID, "it can change nothing in "+r.Dir, r.ReadOnly)
		}
		if r.State == remote.StateRunning {
			add(OK, "agent "+r.ID, "running", "")
			if !r.LoginEndsAt.IsZero() && time.Until(r.LoginEndsAt) < LoginWarning && !sandboxWarned {
				sandboxWarned = true
				add(Warn, "sandboxes", "their login ends on "+r.LoginEndsAt.Local().Format("Mon 2 Jan 15:04"), "sign in again before then: hauth remote login "+r.ID)
			}
			continue
		}
		if r.Stopping {
			add(OK, "agent "+r.ID, "stopping", "")
			continue
		}
		if r.State == remote.StateStopped {
			add(OK, "agent "+r.ID, "stopped; to start it: hauth remote start "+r.ID, "")
			continue
		}
		if r.NeedsLogin {
			add(Fail, "agent "+r.ID, "waiting for a sign-in", "sign in from the page, or: hauth remote login "+r.ID)
			continue
		}
		if r.AsksConsent {
			add(Fail, "agent "+r.ID, "Claude asks whether you allow Remote Control", "answer on the page, or: hauth remote connect "+r.ID)
			continue
		}
		detail := string(r.State)
		if r.Why != "" {
			detail += ": " + r.Why
		}
		add(Fail, "agent "+r.ID, detail, "hauth remote logs "+r.ID)
	}
	for _, ad := range adapter.All() {
		out = append(out, h.login(ctx, ad, used[ad.Name()])...)
	}
	return out
}

// actsAsUser reports whether what leaves this host for the tailnet carries its
// owner's login. A tagged node has no user.
func (h *Host) actsAsUser(ctx context.Context) bool {
	out, err := h.run(ctx, "tailscale", "status", "--json", "--peers=false")
	if err != nil {
		return false
	}
	var status struct{ Self *struct{ Tags []string } }
	return json.Unmarshal([]byte(out), &status) == nil && status.Self != nil && len(status.Self.Tags) == 0
}

// login checks one CLI. Missing or signed-out ones only matter when a
// remote needs them.
func (h *Host) login(ctx context.Context, ad adapter.Adapter, needed bool) []Check {
	name := ad.Name()
	if !installer.Installed(name) {
		if needed {
			return []Check{{Fail, name, "not installed, or too old", "hauth install " + name}}
		}
		return nil
	}
	st, err := ad.Probe(ctx, true)
	switch {
	case err != nil:
		return []Check{{Warn, name, "could not check the login: " + err.Error(), ""}}
	case st.Source == adapter.SourceNone || st.Valid == adapter.ValidityInvalid:
		if !needed {
			return []Check{{OK, name, "not signed in, and no agent on this host needs it", ""}}
		}
		return []Check{{Fail, name, "not signed in", "sign in from the page, or: hauth login " + name}}
	case !st.LoginEndsAt.IsZero() && time.Until(st.LoginEndsAt) < LoginWarning:
		return []Check{{Warn, name, "the login ends on " + st.LoginEndsAt.Local().Format("Mon 2 Jan 15:04"), "sign in again before then: hauth login " + name}}
	}
	return []Check{{OK, name, "signed in", ""}}
}

// mapsUsers reports whether this user has the ranges rootless Podman needs, and
// where the next free one starts. Hosts that keep them elsewhere than in files
// get the benefit of the doubt.
func (h *Host) mapsUsers() (free int, ok bool) {
	free, ok = 100000, true
	for _, file := range []string{"/etc/subuid", "/etc/subgid"} {
		data, err := os.ReadFile(filepath.Join(h.cfg.Root, file))
		if err != nil {
			continue
		}
		found := false
		for line := range strings.Lines(string(data)) {
			parts := strings.Split(strings.TrimSpace(line), ":")
			found = found || parts[0] == h.user() || parts[0] == strconv.Itoa(h.cfg.UID)
			if len(parts) == 3 {
				start, _ := strconv.Atoi(parts[1])
				size, _ := strconv.Atoi(parts[2])
				free = max(free, start+size)
			}
		}
		ok = ok && found
	}
	return free, ok
}

// disk warns before the sandboxes' image, builds and clones fill it.
func (h *Host) disk() (Check, bool) {
	free := h.cfg.FreeBytes
	if free == nil {
		free = freeBytes
	}
	n, err := free(h.cfg.Home)
	if err != nil {
		return Check{}, false
	}
	detail := fmt.Sprintf("%.1f GB free", float64(n)/1e9)
	if n < 100e6 {
		return Check{Fail, "disk", "full: nothing can be saved, by hauth or by an agent", "free some space"}, true
	}
	if n < 5e9 {
		return Check{Warn, "disk", detail + ": the sandboxes, their tools and your projects need more", "free some space: podman system df shows what the sandboxes take"}, true
	}
	return Check{OK, "disk", detail, ""}, true
}

func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	err := syscall.Statfs(path, &st)
	return st.Bavail * uint64(st.Bsize), err
}

// memory warns about hosts where one build can take everything down.
func (h *Host) memory() (Check, bool) {
	data, err := os.ReadFile(h.cfg.MemInfo)
	if err != nil {
		return Check{}, false
	}
	var ram, swap int
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, _ := strconv.Atoi(fields[1])
		switch fields[0] {
		case "MemTotal:":
			ram = kb >> 10
		case "SwapTotal:":
			swap = kb >> 10
		}
	}
	// A container may get less than the machine has.
	if data, err := os.ReadFile(filepath.Join(h.cfg.Root, "/sys/fs/cgroup/memory.max")); err == nil {
		if limit, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && limit>>20 < ram {
			ram, swap = limit>>20, 0
		}
	}
	detail := fmt.Sprintf("%d MB of memory, %d MB of swap", ram, swap)
	if ram+swap < 3500 {
		return Check{Warn, "memory", detail + ": agents and builds need about 4 GB together", "add swap or a bigger plan"}, true
	}
	return Check{OK, "memory", detail, ""}, true
}
