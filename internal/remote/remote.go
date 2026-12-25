// Package remote keeps the vendors' own remote control servers running, one
// per project for Claude and one per host for Codex and opencode.
//
// On a server, systemd does the supervision, so sessions survive a hauth
// restart or upgrade. Where there is none, as in a container, `hauth agent`
// does it itself. Either way the unit files are the only record. States come
// from the supervisor and exit codes; the vendors' output is shown to the user
// but never interpreted.
package remote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/claude"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/installer"
)

// State of a remote, derived from its service.
type State string

const (
	StateRunning  State = "running"
	StateRetrying State = "retrying" // it exited, and will be started again
	StateFailed   State = "failed"
	StateStopped  State = "stopped" // its owner stopped it; it stays so after a reboot
)

// Remote is one supervised remote control server.
type Remote struct {
	ID      string    `json:"id"`
	Harness string    `json:"harness"`
	Name    string    `json:"name"`
	Dir     string    `json:"dir"`
	URL     string    `json:"url,omitempty"`
	Place   string    `json:"place"`
	Access  string    `json:"access"`
	Cluster string    `json:"cluster,omitempty"` // context and namespace
	State   State     `json:"state"`
	Since   time.Time `json:"since,omitzero"`
	// StartsAgents is set for an agent that may start others, and Parent
	// names the one that started this one.
	StartsAgents bool   `json:"starts_agents,omitempty"`
	Parent       string `json:"parent,omitempty"`
	// NeedsLogin is set for a container whose own login is missing.
	NeedsLogin bool `json:"needs_login,omitempty"`
	// LoginEndsAt is when the sandboxes' login ends, when known.
	LoginEndsAt time.Time `json:"login_ends_at,omitzero"`
	// Link opens the agent in Claude, once its server has said where.
	Link string `json:"link,omitempty"`
	// Starting is set for the moment a server takes to say it.
	Starting bool `json:"starting,omitempty"`
	// Stopping is set while a server ends what it was doing, before it is
	// stopped or started again.
	Stopping bool `json:"stopping,omitempty"`
	// Offline is set while it runs without a connection to Claude.
	Offline bool `json:"offline,omitempty"`
	// AsksConsent is set while Claude waits for its user to allow Remote
	// Control, which it asks once per login.
	AsksConsent bool `json:"asks_consent,omitempty"`
	// Log holds the server's last lines when it is not running.
	Log []string `json:"log,omitempty"`
	// Why is the line of the log that says best why it does not run, for one
	// that should.
	Why string `json:"why,omitempty"`
	// NeedsCLI is set when it cannot run because the CLI of the server is
	// missing or damaged. In a sandbox, hauth installs it again by itself.
	NeedsCLI bool `json:"needs_cli,omitempty"`
	// ReadOnly is what to do about a project that it cannot change.
	ReadOnly string `json:"read_only,omitempty"`
	// Version is the installed Claude, where its own installer keeps it, and
	// Behind is set while the agent still runs an older one.
	Version string `json:"version,omitempty"`
	Behind  bool   `json:"behind,omitempty"`
	// ChangedAt is when it was added or last changed; the page offers the
	// settings of the latest one for the next.
	ChangedAt time.Time `json:"changed_at,omitzero"`
}

// Harnesses lists the CLIs hauth can supervise, in display order.
var Harnesses = []string{"claude", "codex", "opencode"}

var (
	// ErrUnavailable means this host runs systemd, but this shell or service
	// cannot reach the user's part of it (a su shell without a login session).
	ErrUnavailable = errors.New("remote control needs a systemd user session on this host")
	// ErrNoSystemd means hauth runs the agents itself.
	ErrNoSystemd    = errors.New("there is no systemd here: `hauth agent` runs the agents itself")
	errNeedsSystemd = errors.New("containers and clusters need a server with systemd")
	errNotServed    = errors.New("there is no systemd here, and no `hauth agent` running that would keep agents up: start it first")
)

// Config wires a Manager.
type Config struct {
	Home string
	// Self is the hauth binary, used by units that need its help.
	Self   string
	Runner common.Runner
	// Stream runs a long command with its output going to out; replaced in
	// tests.
	Stream func(ctx context.Context, out io.Writer, stdin, name string, args ...string) error
	// Install puts a vendor's CLI on this host; replaced in tests.
	Install func(ctx context.Context, harness string, logf func(string, ...any)) error
	// PageLocked reports why any program of this machine could open the page,
	// or nil. Without it, no agent runs in a fence.
	PageLocked func() error
}

// Manager creates, lists, and removes remotes.
type Manager struct {
	cfg Config
	own atomic.Pointer[supervisor] // set while this process runs the agents
	// onSystemd is set once systemd answered, not to ask it before each call.
	onSystemd atomic.Bool
	links     sync.Map // remote id -> seenLink
}

// Home is the home directory the manager works in.
func (m *Manager) Home() string { return m.cfg.Home }

// New builds a Manager.
func New(cfg Config) *Manager {
	if cfg.Runner == nil {
		cfg.Runner = common.ExecRunner
	}
	return &Manager{cfg: cfg}
}

func (m *Manager) unitDir() string {
	return filepath.Join(m.cfg.Home, ".config", "systemd", "user")
}

func (m *Manager) systemctl(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, stderr, code, err := m.cfg.Runner(ctx, "systemctl", append([]string{"--user"}, args...)...)
	if err != nil {
		return "", fmt.Errorf("systemctl %s: %w", args[0], err)
	}
	if code != 0 {
		return "", fmt.Errorf("systemctl %s: %s", args[0], strings.TrimSpace(stderr))
	}
	return out, nil
}

// Available reports why remotes cannot run here, or nil.
func (m *Manager) Available(ctx context.Context) error {
	m.onSystemd.Store(false)
	_, err := m.services(ctx)
	return err
}

func (m *Manager) specs() (map[string]Spec, error) {
	files, err := os.ReadDir(m.unitDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := map[string]Spec{}
	for _, f := range files {
		id, isAgent := strings.CutPrefix(strings.TrimSuffix(f.Name(), unitSuffix), unitPrefix)
		if !isAgent || f.Name() != unitName(id) || !idPattern.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.unitDir(), f.Name()))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			continue // just removed, or of another user
		}
		if err != nil {
			return nil, err // not the same as an agent that is gone
		}
		if s, ok := parseSpec(string(data)); ok {
			out[id] = s
		}
	}
	return out, nil
}

// List returns every remote with its live state.
func (m *Manager) List(ctx context.Context) ([]Remote, error) {
	specs, err := m.specs()
	if err != nil || len(specs) == 0 {
		return nil, err
	}
	run, err := m.services(ctx)
	if err != nil {
		return nil, err
	}
	ids := slices.Sorted(maps.Keys(specs))
	states, err := run.show(ctx, ids)
	if err != nil {
		return nil, err
	}
	signedIn, loginEndsAt := m.sandboxLogin()
	remotes := make([]Remote, 0, len(ids))
	for _, id := range ids {
		s := specs[id]
		p := states[id]
		r := Remote{ID: id, Harness: s.Harness, Name: s.Name, Dir: s.Dir, URL: s.URL,
			Place: s.Place, Access: s.Access, StartsAgents: s.StartsAgents, Parent: s.Parent, NeedsLogin: s.apart() && !signedIn || p.Text == statusNeedsLogin,
			State: stateOf(p.Active, p.Sub), Stopping: p.Active == "deactivating", Since: p.Since}
		if s.apart() && signedIn {
			r.LoginEndsAt = loginEndsAt
		}
		if info, err := os.Stat(filepath.Join(m.unitDir(), unitName(id))); err == nil {
			r.ChangedAt = info.ModTime()
		}
		if s.Place != PlaceKubernetes {
			r.ReadOnly = ReadOnly(s.Dir)
		}
		// The unit of a cluster remote is only active once the agent serves.
		if s.Place == PlaceKubernetes {
			r.Cluster = s.Context + "/" + s.Namespace
			if p.Active == "activating" {
				r.State = StateRetrying
			}
		}
		if r.State == StateStopped {
			r.NeedsLogin = false // it asks for nothing until it is started
		}
		if r.Harness == "claude" && s.Place != PlaceKubernetes {
			r.Version, r.Behind = m.claudeOf(s, r.Since)
			r.Behind = r.Behind && r.State == StateRunning
		}
		if r.State != StateRunning {
			r.Log = m.Log(ctx, id, 6)
			if _, err := os.Stat(s.Dir); errors.Is(err, fs.ErrNotExist) && s.Place != PlaceKubernetes {
				r.Log = []string{"Its folder is gone: " + s.Dir}
			}
			if r.State != StateStopped { // that one is not to be woken for an answer
				r.AsksConsent = r.Harness == "claude" && slices.ContainsFunc(r.Log, asksConsent)
				r.Why = why(r.Log)
				if s.Place == PlaceHost && m.missing(s.Harness) {
					r.NeedsCLI = true
					r.Why = fmt.Sprintf("%[1]s is missing or damaged: run `hauth install %[1]s`", s.Harness)
				}
			}
		} else if r.Harness == "claude" && s.Place != PlaceKubernetes { // the journal has no output of a pod
			if p.Active == "activating" { // building its container can take minutes
				r.Starting = true
			} else {
				r.Link, r.Offline = m.reach(ctx, r)
				r.Starting = r.Link == "" && time.Since(r.Since) < startingFor
			}
		}
		remotes = append(remotes, r)
	}
	return remotes, nil
}

// startingFor bounds how long a server without an address counts as starting,
// should Claude stop printing one.
const startingFor = 30 * time.Second

var (
	// serverEnd is what hauth adds after a server's own words.
	serverEnd = regexp.MustCompile(`^error: \S+ (exited with \d+|ended by .+)$`)
	ownError  = regexp.MustCompile(`(?i)^\W*(\w*error|fatal|panic): `)
	complaint = regexp.MustCompile(`(?i)\b(error|fail(ed|ure)?|fatal|denied|refused|invalid|unknown|cannot|can't|could not|unable|not|no|already|must|required|gone)\b`)
)

// why picks what explains the end of a server: its own error if it printed
// one, or its last words when they complain, which "exited with 1" does not
// repeat. One that was killed had no say.
func why(log []string) string {
	if len(log) == 0 {
		return ""
	}
	said, end := log[:len(log)-1], log[len(log)-1]
	if serverEnd.MatchString(end) && !strings.Contains(end, " ended by ") {
		for i, line := range slices.Backward(said) {
			if serverEnd.MatchString(line) {
				break // the run before
			}
			if ownError.MatchString(line) || i == len(said)-1 && complaint.MatchString(line) {
				end = line
				break
			}
		}
	}
	return strings.TrimPrefix(strings.TrimPrefix(end, "Error: "), "error: ")
}

func asksConsent(line string) bool {
	return strings.Contains(line, "Enable Remote Control?") && strings.Contains(line, "no answer")
}

func stateOf(active, sub string) State {
	switch active {
	case "active", "reloading":
		return StateRunning
	case "activating":
		if sub == "auto-restart" || sub == "auto-restart-queued" {
			return StateRetrying
		}
		return StateRunning
	case "failed":
		return StateFailed
	}
	return StateStopped
}

var escapes = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|[\]PX^_][^\x07\x1b]*(\x07|\x1b\\)?|[ -/]*[0-~])`)

// printable drops what a terminal would obey: an agent's output is shown in
// its owner's terminal.
func printable(line string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, escapes.ReplaceAllString(line, ""))
}

// Logs returns the last output of an agent, or an error when none has this id.
func (m *Manager) Logs(ctx context.Context, id string, n int) ([]string, error) {
	if _, err := m.known(id); err != nil {
		return nil, err
	}
	return m.Log(ctx, id, n), nil
}

// Log returns the server's last output lines, oldest first.
func (m *Manager) Log(ctx context.Context, id string, n int) []string {
	var lines []string
	for line := range strings.Lines(m.output(ctx, id, time.Time{}, n)) {
		line = strings.TrimSpace(printable(line))
		// Codex mixes machine-readable events with its messages, and podman
		// echoes the name of the container it stops.
		if line != "" && !strings.HasPrefix(line, "{") && line != containerName(id) {
			lines = append(lines, line)
		}
	}
	return lines
}

// Resolve checks a request and fills its defaults.
func (m *Manager) Resolve(s Spec) (Spec, error) {
	if !slices.Contains(Harnesses, s.Harness) {
		return s, fmt.Errorf("%q has no remote control hauth can supervise (supported: %s)",
			s.Harness, strings.Join(Harnesses, ", "))
	}
	if s.perProject() {
		if IsAddress(s.Dir) {
			s.Repo, s.Dir = s.Dir, ""
		}
		s.Repo = repoAddress(s.Repo)
		if s.Place == PlaceKubernetes {
			kube, err := s.resolveKube()
			if err != nil {
				return s, err
			}
			s = kube
		} else if s.Repo != "" {
			dir, err := m.cloneDir(s.Repo, s.Dir)
			if err != nil {
				return s, err
			}
			s.Dir = dir
		}
		if s.Place != PlaceKubernetes {
			dir, err := m.projectDir(s.Dir)
			if err != nil {
				return s, err
			}
			s.Dir = dir
		}
	} else {
		if s.Dir != "" && s.Dir != m.cfg.Home {
			return s, fmt.Errorf("%s serves the whole host: leave the folder out", s.Harness)
		}
		s.Dir = m.cfg.Home
	}
	switch s.Place {
	case "":
		s.Place = PlaceHost
	case PlaceHost:
	case PlaceKubernetes:
		if s.Harness != "claude" {
			return s, fmt.Errorf("%s cannot run in a cluster yet", s.Harness)
		}
	case PlaceContainer, PlaceMicroVM, PlaceFence:
		if s.Harness != "claude" {
			return s, fmt.Errorf("%s cannot run in a sandbox yet", s.Harness)
		}
		if s.sandboxed() && strings.ContainsAny(s.Dir, ":,") {
			return s, errors.New("a sandbox cannot use a folder with a colon or a comma in its path")
		}
	default:
		return s, fmt.Errorf("unknown place %q (host, container, microvm, fence or kubernetes)", s.Place)
	}
	switch s.Access {
	case "":
		s.Access = AccessAsk
	case AccessAsk:
	case AccessFull:
		if s.Harness != "claude" {
			return s, fmt.Errorf("set %s's permissions in its own configuration", s.Harness)
		}
	default:
		return s, fmt.Errorf("unknown access %q (ask or full)", s.Access)
	}
	if s.Image != "" && ((!s.sandboxed() && s.Place != PlaceKubernetes) || strings.HasPrefix(s.Image, "-")) {
		return s, errors.New("an image only applies to a sandbox")
	}
	if s.StartsAgents && s.Place != PlaceContainer {
		return s, errors.New("only an agent in a container can be allowed to start others")
	}
	if s.StartsAgents && s.Parent != "" {
		return s, errors.New("an agent started by another one cannot start more")
	}
	if s.Name = strings.TrimSpace(s.Name); s.Name == "" {
		s.Name = s.Harness
		if s.perProject() {
			s.Name = filepath.Base(s.Dir)
		}
	}
	if s.Place != PlaceKubernetes && s.Context+s.Namespace+s.Runtime != "" {
		return s, errors.New("a context, namespace or runtime class only applies to Kubernetes")
	}
	if strings.HasPrefix(s.Name, "-") {
		return s, errors.New("the name cannot start with a dash")
	}
	if s.URL != "" {
		if s.Harness != "opencode" {
			return s, errors.New("only opencode takes a URL")
		}
		u, err := url.Parse(s.URL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return s, fmt.Errorf("%q is not an http(s) URL", s.URL)
		}
	}
	if err := m.checkNesting(s); err != nil {
		return s, err
	}
	for what, v := range map[string]string{"name": s.Name, "folder": s.Dir, "URL": s.URL, "image": s.Image, "repository": s.Repo, "parent": s.Parent, "context": s.Context, "runtime class": s.Runtime} {
		if err := checkText(what, v); err != nil {
			return s, err
		}
	}
	return s, nil
}

func parseRepo(repo string) (*url.URL, error) {
	u, err := url.Parse(repo)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		// It may hold a password.
		return nil, errors.New("the address of a repository starts with https://")
	}
	if u.User != nil {
		return nil, errors.New("leave the credentials out of the repository address: sign in to its site instead")
	}
	return u, nil
}

// resolveNew follows the symlinks of a path whose last parts may not exist
// yet.
func resolveNew(dir string) (string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if !errors.Is(err, fs.ErrNotExist) {
		return real, err
	}
	name := filepath.Base(dir)
	if _, err := os.Lstat(dir); err == nil {
		return "", fmt.Errorf("%s is a broken link", dir)
	}
	if strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("%s would be a hidden folder", dir)
	}
	parent, err := resolveNew(filepath.Dir(dir))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, name), nil
}

// makeDir creates a project folder that does not exist yet.
func makeDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		up := filepath.Dir(dir)
		for _, err := os.Stat(up); err != nil && up != "/"; _, err = os.Stat(up) {
			up = filepath.Dir(up)
		}
		return creating(up, err)
	}
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return fmt.Errorf("%s changed while it was being prepared", dir)
	}
	return nil
}

// projectDir accepts a folder, existing or to be created, below the home
// directory. The home directory itself is refused because trusting it would
// trust everything in it, and dot folders because they hold credentials.
func (m *Manager) projectDir(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("choose a project folder")
	}
	if rest, ok := strings.CutPrefix(dir, "~/"); ok {
		dir = filepath.Join(m.cfg.Home, rest)
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(m.cfg.Home, dir)
	}
	real, err := resolveNew(filepath.Clean(dir))
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(real); err == nil && !info.IsDir() {
		return "", fmt.Errorf("%s is not a folder", dir)
	}
	home, err := filepath.EvalSymlinks(m.cfg.Home)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(home, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%s is outside your home directory", dir)
	}
	if rel == "." {
		return "", errors.New("choose a project folder, not your home directory")
	}
	if strings.HasPrefix(rel, ".") {
		return "", fmt.Errorf("%s is a hidden folder", dir)
	}
	// Claude records trust on the repository root, so a folder inside a
	// repository would silently trust more than what was chosen.
	for up := filepath.Dir(real); up != home && len(up) > len(home); up = filepath.Dir(up) {
		if _, err := os.Stat(filepath.Join(up, ".git")); err == nil {
			if _, err := os.Stat(filepath.Join(real, ".git")); err != nil {
				return "", fmt.Errorf("%s is inside a repository: choose its root, %s", dir, up)
			}
			break
		}
	}
	return real, nil
}

// checkNesting refuses a project folder inside another one when either agent
// is sandboxed. The outer agent could replace the inner folder with a link to
// any place of the host, which the next start would then hand to the sandbox.
func (m *Manager) checkNesting(s Spec) error {
	if !s.perProject() || s.Place == PlaceKubernetes {
		return nil
	}
	specs, err := m.specs()
	if err != nil {
		return err
	}
	for id, o := range specs {
		if id == s.ID() || !o.perProject() || o.Place == PlaceKubernetes || (!s.apart() && !o.apart()) {
			continue
		}
		if strings.HasPrefix(s.Dir+"/", o.Dir+"/") || strings.HasPrefix(o.Dir+"/", s.Dir+"/") {
			return fmt.Errorf("%s overlaps %s, the folder of the agent %s: one of them would not stay in its sandbox", s.Dir, o.Dir, o.Name)
		}
	}
	return nil
}

// Add creates (or updates) a remote, starts it, and makes it start at boot.
// For Claude it also marks the folder as trusted: callers must have told the
// user that the folder's own hooks and settings will run. Progress of long
// steps goes to out.
func (m *Manager) Add(ctx context.Context, s Spec, out io.Writer) (added string, failure error) {
	s, err := m.Resolve(s)
	if err != nil {
		return "", err
	}
	if err := m.Available(ctx); err != nil {
		return "", err
	}
	if err := m.checkCodex(s); err != nil {
		return "", err
	}
	if s.Place == PlaceFence {
		if err := m.Fence(); err != nil {
			return "", err
		}
	} else if s.Place != PlaceHost && m.Systemd(ctx) != nil {
		if m.Fence() == nil {
			return "", fmt.Errorf("%w; here, --in fence keeps an agent to its project", errNeedsSystemd)
		}
		return "", errNeedsSystemd
	}
	if s.Place == PlaceMicroVM {
		if err := m.MicroVM(); err != nil {
			return "", err
		}
	}
	// Everything that takes long or may fail comes before touching the agent
	// that already runs, if there is one.
	if m.NeedsInstall(s) {
		if err := m.install(ctx, s.Harness, out); err != nil {
			return "", err
		}
	}
	if _, err := m.program(s); err != nil {
		return "", err
	}
	if s.sandboxed() {
		if err := m.ensureImage(ctx, s, out); err != nil {
			return "", err
		}
	}
	local := s.perProject() && s.Place != PlaceKubernetes
	staging := ""
	if local && s.needsClone() {
		// Cloned here, a private repository needs no login in the sandbox.
		if staging, err = m.clone(ctx, s, out); err != nil {
			return "", err
		}
		clone := staging
		defer func() { _ = os.RemoveAll(clone) }()
	}
	unlock, err := m.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	// Another hauth may have changed things during the download.
	if err := m.checkNesting(s); err != nil {
		return "", err
	}
	if staging != "" {
		if !s.needsClone() {
			staging = ""
		} else if err := checkFree(s); err != nil {
			return "", err
		}
	}
	id := s.ID()
	old, err := m.known(id)
	if s.Parent != "" && (err != nil || old.Parent != s.Parent) {
		if err == nil {
			return "", fmt.Errorf("%s already has an agent", s.Name)
		}
		settled, err := m.settleChild(s)
		if err != nil {
			return "", err
		}
		s = settled
	}
	recorded := err == nil
	replaces, stopped := recorded && old.sandboxed(), recorded && m.Stopped(ctx, id)
	if replaces {
		_ = m.do(ctx, verbStop, id)
		defer func() {
			if failure != nil && !stopped {
				// Whatever is on record starts again, with its container.
				_ = m.do(context.WithoutCancel(ctx), verbStart, id)
			}
		}()
	}
	if staging != "" {
		if err := settle(staging, s.Dir); err != nil {
			return "", err
		}
	} else if local {
		if err := makeDir(s.Dir); err != nil {
			return "", err
		}
	}
	unit, err := m.render(s)
	if err != nil {
		return "", err
	}
	switch {
	case s.sandboxed():
		if err := m.createContainer(ctx, s, out); err != nil {
			return "", err
		}
	case s.Place == PlaceKubernetes:
		if err := m.deploy(ctx, s, !stopped, out); err != nil {
			return "", err
		}
	case s.Harness == "claude" && s.Place != PlaceFence: // that one is prepared from the inside
		if err := claude.PrepareRemote(m.cfg.Home, s.Dir, nil); err != nil {
			return "", fmt.Errorf("trust %s: %w", s.Dir, err)
		}
	case s.Harness == "opencode":
		if err := m.ensureOpencodePassword(); err != nil {
			return "", err
		}
	}
	if replaces && !s.sandboxed() {
		if err := m.removeContainer(ctx, id); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(m.unitDir(), 0o755); err != nil {
		return "", err
	}
	if err := common.WriteFile(filepath.Join(m.unitDir(), unitName(id)), []byte(unit), 0o644); err != nil {
		return "", err
	}
	err = m.reload(ctx)
	if err == nil && stopped {
		return id, nil // new settings are no reason to start it
	}
	if err == nil {
		err = m.do(ctx, verbEnable, id)
	}
	if err != nil {
		if !recorded { // or the next try would take it for one that was stopped
			_ = os.Remove(filepath.Join(m.unitDir(), unitName(id)))
		}
		return "", err
	}
	return id, m.do(ctx, verbRestart, id)
}

// Stopped reports whether the owner stopped a remote.
func (m *Manager) Stopped(ctx context.Context, id string) bool {
	s, err := m.services(ctx)
	return err == nil && s.off(ctx, id)
}

// Refresh writes the units of all remotes again after an update of hauth, or a
// move of its binary. Those that run take it into account at their next start.
func (m *Manager) Refresh(ctx context.Context) error {
	unlock, err := m.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	specs, err := m.specs()
	if err != nil {
		return err
	}
	var errs []error
	for id, s := range specs {
		path := filepath.Join(m.unitDir(), unitName(id))
		info, err := os.Stat(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		unit, err := m.render(s)
		if err != nil {
			continue // its CLI is gone: the unit on disk says so when it starts
		}
		if old, err := os.ReadFile(path); err == nil && string(old) == unit {
			continue
		}
		errs = append(errs, common.WriteFile(path, []byte(unit), 0o644),
			os.Chtimes(path, time.Time{}, info.ModTime())) // when its owner last changed it
	}
	return errors.Join(errs...)
}

// NeedsInstall reports whether adding s first installs its CLI on this host.
// Sandboxes and clusters bring their own.
func (m *Manager) NeedsInstall(s Spec) bool {
	if s.Place != PlaceHost {
		return false
	}
	return m.missing(s.Harness)
}

// missing reports whether this host has no copy of a CLI that could run.
func (m *Manager) missing(name string) bool {
	path, err := m.lookPath(name)
	return err != nil || installer.CutShort(path)
}

func (m *Manager) installer() func(ctx context.Context, harness string, logf func(string, ...any)) error {
	if m.cfg.Install != nil {
		return m.cfg.Install
	}
	return installer.Install
}

func (m *Manager) install(ctx context.Context, harness string, out io.Writer) error {
	unlock, err := m.lockFile(ctx, installer.Lock)
	if err != nil {
		return err
	}
	defer unlock()
	if !m.missing(harness) {
		return nil // another agent's setup just did it
	}
	fmt.Fprintf(out, "Installing %s, once.\n", harness)
	if err := m.installer()(ctx, harness, func(format string, args ...any) { fmt.Fprintf(out, format+"\n", args...) }); err != nil {
		return err
	}
	if path, err := m.lookPath(harness); err == nil && installer.CutShort(path) {
		return fmt.Errorf("%s is damaged and its installer left it so: delete it and try again", path)
	}
	return nil
}

// ResolveChange is Resolve for the page, whose form does not show everything:
// what it leaves empty stays as recorded, so that changing one setting of an
// agent does not weaken another.
func (m *Manager) ResolveChange(want Spec) (Spec, error) {
	s, err := m.Resolve(want)
	if err != nil {
		return s, err
	}
	old, err := m.known(s.ID())
	if err != nil {
		return s, nil
	}
	if s.Parent == "" && old.Parent != "" {
		want.Parent = old.Parent
		if s, err = m.Resolve(want); err != nil {
			return s, err
		}
	}
	if want.Name == "" {
		s.Name = old.Name
	}
	if old.Place != s.Place {
		return s, nil
	}
	if want.Image == "" && old.Image != "" && !strings.HasPrefix(old.Image, publishedName+":") {
		s.Image = old.Image
	}
	if want.Runtime == "" {
		s.Runtime = old.Runtime
	}
	if want.Kubeconfig == "" {
		s.Kubeconfig = old.Kubeconfig
	}
	if want.Kubectl == "" {
		s.Kubectl = old.Kubectl
	}
	return s, nil
}

// Has reports whether a remote is on record.
func (m *Manager) Has(id string) bool {
	_, err := m.known(id)
	return err == nil
}

// Find is the id of the agent that a person means: by its id, the start of it,
// or its name when no other has the same.
func (m *Manager) Find(which string) (string, error) {
	specs, err := m.specs()
	if err != nil {
		return "", err
	}
	if _, ok := specs[which]; ok {
		return which, nil
	}
	if len(specs) == 0 {
		return "", errors.New("no agents yet: hauth remote add claude <folder>")
	}
	var found, all []string
	for id, s := range specs {
		all = append(all, id)
		if which != "" && (strings.EqualFold(s.Name, which) || strings.HasPrefix(id, which)) {
			found = append(found, id)
		}
	}
	slices.Sort(found)
	slices.Sort(all)
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		return "", fmt.Errorf("%q is several agents: %s", which, strings.Join(found, ", "))
	case which == "":
		return "", fmt.Errorf("which agent? %s", strings.Join(all, ", "))
	}
	return "", fmt.Errorf("no agent is called %q, only: %s", which, strings.Join(all, ", "))
}

func (m *Manager) known(id string) (Spec, error) {
	specs, err := m.specs()
	if err != nil {
		return Spec{}, err
	}
	s, ok := specs[id]
	if !ok {
		return Spec{}, fmt.Errorf("no agent has the id %q: `hauth remote list` shows them", id)
	}
	return s, nil
}

// lock keeps other hauth processes, and other requests of this one, from
// changing remotes at the same time. It is never held during a download or an
// image build.
func (m *Manager) lock(ctx context.Context) (unlock func(), err error) {
	return m.lockFile(ctx, "remotes.lock")
}

func (m *Manager) lockFile(ctx context.Context, name string) (unlock func(), err error) {
	return common.LockFile(ctx, m.cfg.Home, name)
}

// Stop stops one remote until Start, also across reboots.
func (m *Manager) Stop(ctx context.Context, id string) error {
	if err := m.turn(ctx, id, 0, verbTurnOff); err != nil {
		return err
	}
	// One that ended badly when told to stop is stopped all the same. There is
	// nothing to forget about the others, which systemd calls an error.
	_ = m.do(ctx, verbForget, id)
	return nil
}

// Start starts one that was stopped.
func (m *Manager) Start(ctx context.Context, id string) error {
	return m.turn(ctx, id, 1, verbTurnOn)
}

func (m *Manager) turn(ctx context.Context, id string, pods int, v verb) error {
	unlock, err := m.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := m.known(id)
	if err != nil {
		return err
	}
	if s.Place == PlaceKubernetes {
		if err := m.scale(ctx, s, pods); err != nil {
			return err
		}
	}
	return m.do(ctx, v, id)
}

// Restart restarts one remote, or starts one that was stopped.
func (m *Manager) Restart(ctx context.Context, id string) error {
	return m.restart(ctx, id, true)
}

// restart leaves a remote that was stopped as it is, unless told otherwise.
func (m *Manager) restart(ctx context.Context, id string, evenStopped bool) error {
	unlock, err := m.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if !evenStopped && m.Stopped(ctx, id) {
		return nil
	}
	s, err := m.known(id)
	if err != nil {
		return err
	}
	if s.Place == PlaceKubernetes {
		if err := errors.Join(m.scale(ctx, s, 1), m.restartPod(ctx, s)); err != nil {
			return err
		}
	}
	if err := m.do(ctx, verbEnable, id); err != nil {
		return err
	}
	return m.do(ctx, verbRestart, id)
}

// LeftError says which part of a remote could not be removed.
type LeftError struct{ Err error }

func (e *LeftError) Error() string { return e.Err.Error() }
func (e *LeftError) Unwrap() error { return e.Err }

// Remove stops a remote and deletes its unit. The project is untouched. When
// its container or pod cannot be removed, it stays, unless force is set: the
// LeftError then only says what was left behind.
func (m *Manager) Remove(ctx context.Context, id string, force bool) error {
	unlock, err := m.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := m.known(id)
	if err != nil {
		return err
	}
	// The unit file is the only record: it goes last, so that whatever fails
	// can be tried again.
	var left []error
	if s.Place == PlaceKubernetes {
		if err := m.undeploy(ctx, s); err != nil {
			left = append(left, fmt.Errorf("%s may still run in %s/%s: %w", containerName(id), s.Context, s.Namespace, err))
		}
	}
	if len(left) == 0 || force {
		if err := m.do(ctx, verbTurnOff, id); err != nil {
			return err
		}
		if s.sandboxed() {
			if err := m.removeContainer(ctx, id); err != nil {
				left = append(left, fmt.Errorf("the container %s may still be there: %w", containerName(id), err))
			}
		}
	}
	if len(left) > 0 && !force {
		return &LeftError{errors.Join(left...)}
	}
	_ = os.RemoveAll(m.DoorDir(id))
	if home, err := os.OpenRoot(m.sandboxHome()); err == nil {
		_ = home.RemoveAll(claudeInUse("", id)) // not through a link that leads out
		_ = home.Close()
	}
	if err := os.Remove(filepath.Join(m.unitDir(), unitName(id))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err = m.reload(ctx)
	// Fails when the unit left no trace, which is the goal.
	_ = m.do(ctx, verbForget, id)
	if len(left) > 0 {
		err = errors.Join(&LeftError{errors.Join(left...)}, err)
	}
	return err
}

// Wake restarts the matching remotes that wait for their next try, so a fresh
// login takes effect at once. Those their owner stopped stay stopped.
func (m *Manager) Wake(ctx context.Context, match func(Remote) bool) error {
	return m.restartEach(ctx, func(r Remote) bool { return r.State != StateRunning && match(r) })
}

// DropLogin restarts the matching remotes after a sign-out: a server that runs
// keeps the login it started with in memory. They then wait for the next one.
func (m *Manager) DropLogin(ctx context.Context, match func(Remote) bool) error {
	if err := m.restartEach(ctx, match); err != nil {
		return fmt.Errorf("signed out, but agents that used this account may go on until you restart them: %w", err)
	}
	return nil
}

func (m *Manager) restartEach(ctx context.Context, match func(Remote) bool) error {
	remotes, err := m.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range remotes {
		if r.State != StateStopped && match(r) {
			errs = append(errs, m.restart(ctx, r.ID, false))
		}
	}
	return errors.Join(errs...)
}

// Connect returns the vendor command the user runs in a terminal to finish
// connecting a phone: pairing for Codex and opencode, the one-time
// confirmation for Claude.
func (m *Manager) Connect(id string) (adapter.Method, error) {
	s, err := m.known(id)
	if err != nil {
		return adapter.Method{}, err
	}
	if s.Place == PlaceKubernetes {
		return s.kubeMethod("remote", "Connect a phone", 15*time.Minute, s.serveArgs()...), nil
	}
	if s.apart() {
		am := adapter.Method{ID: "remote", Title: "Connect a phone", Timeout: 15 * time.Minute}
		if s.Place == PlaceFence {
			return m.fenceMethod(am, id, append(s.serveArgs(), "--beside")...), nil
		}
		am.Argv = m.runArgs(s, append(s.serveArgs(), "--beside")...)
		return am, nil
	}
	bin, err := m.lookPath(s.Harness)
	if err != nil {
		return adapter.Method{}, err
	}
	am := adapter.Method{ID: "remote", Title: "Connect a phone", Cwd: s.Dir, Timeout: 15 * time.Minute}
	switch s.Harness {
	case "claude":
		am.Argv = append([]string{bin}, claudeArgs(s)...)
		am.Unset = claudeUnset
	case "codex":
		am.Argv = []string{bin, "remote-control", "pair"}
	case "opencode":
		if s.URL == "" {
			return adapter.Method{}, errors.New("set the address your phone uses to reach opencode first (hauth remote add opencode --url https://...)")
		}
		env, err := m.opencodeEnv()
		if err != nil {
			return adapter.Method{}, err
		}
		am.Argv = []string{bin, "pair", "--url", s.URL}
		am.Env = env
	}
	return am, nil
}

// Allow returns the command that gives Claude the user's yes to Remote
// Control. Call it only when the user said so: it answers for them.
func (m *Manager) Allow(id string) (adapter.Method, error) {
	s, err := m.known(id)
	if err != nil {
		return adapter.Method{}, err
	}
	if s.Harness != "claude" {
		return adapter.Method{}, fmt.Errorf("%s does not ask for this", s.Harness)
	}
	am, err := m.Connect(id)
	am.Timeout = 2 * time.Minute
	am.Grace = max(am.Grace, 10*time.Second)
	am.Detect = func() adapter.Detector {
		return adapter.NewLineDetector(
			adapter.Rule{Pattern: regexp.MustCompile(`Enable Remote Control\? \(y/n\)`), Kind: adapter.EventPrompt, Once: true, Respond: "y\r"},
			adapter.Rule{Pattern: regexp.MustCompile(`\bConnected\b`), Kind: adapter.EventSuccess, Once: true},
		)
	}
	return am, err
}

func (m *Manager) opencodeEnv() (map[string]string, error) {
	data, err := os.ReadFile(m.opencodeEnvPath())
	if err != nil {
		return nil, err
	}
	_, v, ok := strings.Cut(strings.TrimSpace(string(data)), "=")
	if !ok {
		return nil, fmt.Errorf("%s is malformed", m.opencodeEnvPath())
	}
	return map[string]string{"OPENCODE_PASSWORD": v}, nil
}

func (m *Manager) ensureOpencodePassword() error {
	if _, err := m.opencodeEnv(); err == nil {
		return nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.opencodeEnvPath()), 0o700); err != nil {
		return err
	}
	return common.WriteFile(m.opencodeEnvPath(), []byte("OPENCODE_PASSWORD="+hex.EncodeToString(b)+"\n"), 0o600)
}
