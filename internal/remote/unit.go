package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	unitPrefix = "hauth-remote-"
	unitSuffix = ".service"
	// OpencodePort is the loopback port `opencode serve` listens on.
	OpencodePort = "4096"
)

// Spec is what the user asked for. It is written into the unit's [X-Hauth]
// section, which systemd ignores, so the unit file is the only record.
type Spec struct {
	Harness string
	Name    string
	Dir     string // project folder; the home directory for per-host remotes
	URL     string // opencode only: address the phone uses to reach it
	Place   string // PlaceHost, PlaceContainer, PlaceMicroVM, PlaceFence or PlaceKubernetes
	Access  string // AccessAsk or AccessFull
	Image   string // container image; empty for hauth's own
	Repo    string // cloned into Dir when the folder has no repository yet

	StartsAgents bool   // it may start others; containers only
	Parent       string // the agent that started this one

	// Kubernetes only.
	Context   string // kubectl context, never guessed
	Namespace string
	Runtime   string // runtime class, e.g. gvisor or kata; empty for the default
	// Where kubectl and its configuration are, when a service would not find
	// them by itself.
	Kubectl    string
	Kubeconfig string
}

var (
	idPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,80}$`)
	slugPattern = regexp.MustCompile(`[^a-z0-9]+`)
)

// claudeRetry is how long to wait before Claude's server is started again: any
// sooner and it finds its folder "already served".
const claudeRetry = 90 * time.Second

// claudeUnset would replace the claude.ai login that Remote Control needs.
var claudeUnset = []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}

func (s Spec) perProject() bool { return s.Harness == "claude" }

// ID is stable for a harness and folder, so adding the same one twice
// updates it.
func (s Spec) ID() string {
	if !s.perProject() {
		return s.Harness
	}
	slug := strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(filepath.Base(s.Dir)), "-"), "-")
	limit := 40
	if s.Place == PlaceKubernetes {
		limit = 30 // a StatefulSet's name takes at most 52 characters
	}
	if len(slug) > limit {
		slug = strings.Trim(slug[:limit], "-")
	}
	where := s.Dir
	if s.Place == PlaceKubernetes {
		where = strings.Join([]string{s.Context, s.Namespace, s.Repo}, "\n")
	}
	sum := sha256.Sum256([]byte(where))
	parts := []string{s.Harness}
	if slug != "" {
		parts = append(parts, slug)
	}
	return strings.Join(append(parts, hex.EncodeToString(sum[:3])), "-")
}

func unitName(id string) string { return unitPrefix + id + unitSuffix }

// quoteArg renders one ExecStart argument: quoted, with systemd's specifier
// (%) and variable ($) expansion turned off.
func quoteArg(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`).Replace(s) + `"`
}

// escapeValue renders a plain directive value, where only % is special.
func escapeValue(s string) string { return strings.ReplaceAll(s, "%", "%%") }

func checkText(what, s string) error {
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s contains a control character", what)
		}
	}
	if strings.HasSuffix(s, `\`) || strings.TrimSpace(s) != s {
		return fmt.Errorf("%s ends with a backslash or a space", what)
	}
	return nil
}

func (m *Manager) lookPath(bin string) (string, error) {
	// The installer's directory wins: a login shell puts it first too, and
	// it is often missing from a service's PATH.
	local := filepath.Join(m.cfg.Home, ".local", "bin", bin)
	if info, err := os.Stat(local); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		return local, nil
	}
	if p, err := exec.LookPath(bin); err == nil {
		return filepath.Abs(p)
	}
	return "", fmt.Errorf("%s is not installed", bin)
}

func (m *Manager) opencodeEnvPath() string {
	return filepath.Join(m.cfg.Home, ".config", "hauth", "opencode.env")
}

// command returns the foreground command of a remote.
func (m *Manager) command(s Spec) ([]string, error) {
	bin, err := m.program(s)
	if err != nil {
		return nil, err
	}
	if s.Place == PlaceKubernetes {
		return []string{m.cfg.Self, "remote", "watch", s.ID()}, nil
	}
	if s.sandboxed() {
		return []string{bin, "start", "--attach", containerName(s.ID())}, nil
	}
	if s.Place == PlaceFence {
		return m.fenced(s.ID(), s.serveArgs()...), nil
	}
	argv, err := m.server(s)
	if err == nil && s.Harness == "claude" {
		argv = append([]string{m.cfg.Self, "remote", "quietly", "--"}, argv...)
	}
	return argv, err
}

// server returns the command of a remote that runs on the host itself.
func (m *Manager) server(s Spec) ([]string, error) {
	bin, err := m.program(s)
	if err != nil {
		return nil, err
	}
	switch s.Harness {
	case "claude":
		return append([]string{bin}, claudeArgs(s)...), nil
	case "codex":
		return []string{m.cfg.Self, "remote", "hold-codex"}, nil
	case "opencode":
		return []string{bin, "serve", "--service", "--hostname", "127.0.0.1", "--port", OpencodePort}, nil
	}
	return nil, fmt.Errorf("%s has no remote control hauth can supervise", s.Harness)
}

// program finds what a unit runs, without looking into the project.
func (m *Manager) program(s Spec) (string, error) {
	switch {
	case s.Place == PlaceKubernetes || s.Place == PlaceFence:
		return m.cfg.Self, nil
	case s.sandboxed():
		bin, err := exec.LookPath("podman")
		if err != nil {
			return "", m.Podman()
		}
		return bin, nil
	}
	return m.lookPath(s.Harness)
}

// hasCommit reports whether dir is the root of a git repository with at
// least one commit, which `claude --spawn worktree` needs.
func hasCommit(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return false
	}
	return exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", "HEAD").Run() == nil
}

func (m *Manager) render(s Spec) (string, error) {
	argv, err := m.command(s)
	if err != nil {
		return "", err
	}
	args := make([]string, len(argv))
	for i, a := range argv {
		args[i] = quoteArg(a)
	}

	restart := strconv.Itoa(int(retryAfter.Seconds()))
	extra := ""
	switch s.Harness {
	case "claude":
		restart = strconv.Itoa(int(claudeRetry.Seconds()))
		extra = "UnsetEnvironment=" + strings.Join(claudeUnset, " ") + "\n"
		if s.sandboxed() {
			// The stop signal does not reach the inside of a micro-VM.
			grace := "25"
			if s.Place == PlaceMicroVM {
				grace = "3"
			}
			podman, name := quoteArg(argv[0]), containerName(s.ID())
			// Long enough to build the image again.
			extra = "TimeoutStartSec=30min\nExecStartPre=" + quoteArg(m.cfg.Self) + " remote ensure " + s.ID() + "\n" +
				"ExecStop=" + podman + " stop --time " + grace + " " + name + "\n" +
				"ExecStopPost=-" + podman + " container cleanup " + name + "\n"
		}
	case "opencode":
		extra = "Environment=" + quoteEnv(gitSystem+"="+authorConfig(m.cfg.Home)) + "\n" +
			"EnvironmentFile=" + escapeValue(m.opencodeEnvPath()) + "\n"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Written by hauth. Change it with `hauth remote`, not by hand.\n")
	fmt.Fprintf(&b, "[Unit]\nDescription=%s remote control (%s)\nStartLimitIntervalSec=0\n\n", s.Harness, escapeValue(s.Name))
	kind, dir := "Type=exec", s.Dir
	if s.Place == PlaceKubernetes {
		// Starting lasts until the agent serves, however long that takes.
		kind, dir, restart = "Type=notify\nNotifyAccess=main\nTimeoutStartSec=infinity", m.cfg.Home, "15"
	}
	fmt.Fprintf(&b, "[Service]\n%s\nWorkingDirectory=%s\n", kind, escapeValue(dir))
	fmt.Fprintf(&b, "Environment=%s\n%s", quoteEnv("PATH="+servicePath(m.cfg.Home)), extra)
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(args, " "))
	fmt.Fprintf(&b, "StandardInput=null\nRestart=always\nRestartSec=%s\n", restart)
	// Codex refuses a group-writable socket directory, which is what the
	// user manager's default umask gives on Debian and Ubuntu.
	b.WriteString("UMask=0022\n")
	// Signal the server alone so it can close its sessions; and one build
	// killed for memory must not take every session down with it.
	b.WriteString("KillMode=mixed\nTimeoutStopSec=30\nOOMPolicy=continue\n\n")
	b.WriteString("[Install]\nWantedBy=default.target\n\n")
	b.WriteString("[X-Hauth]\n" + s.record())
	return b.String(), nil
}

// record is what the unit file remembers of a remote; parseSpec reads it.
func (s Spec) record() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Harness=%s\nName=%s\nDir=%s\n", s.Harness, s.Name, s.Dir)
	for _, kv := range [][2]string{{"URL", s.URL}, {"Place", s.Place}, {"Access", s.Access}, {"Image", s.Image}, {"Repo", s.Repo},
		{"StartsAgents", map[bool]string{true: "yes"}[s.StartsAgents]}, {"Parent", s.Parent},
		{"Context", s.Context}, {"Namespace", s.Namespace}, {"Runtime", s.Runtime},
		{"Kubectl", s.Kubectl}, {"Kubeconfig", s.Kubeconfig}} {
		if kv[1] != "" {
			fmt.Fprintf(&b, "%s=%s\n", kv[0], kv[1])
		}
	}
	return b.String()
}

// quoteEnv renders an Environment= assignment: % is special, $ is not.
func quoteEnv(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(s) + `"`
}

// parseSpec reads the [X-Hauth] section back.
func parseSpec(unit string) (Spec, bool) {
	var s Spec
	in := false
	for line := range strings.Lines(unit) {
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "[") {
			in = line == "[X-Hauth]"
			continue
		}
		if !in {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "Harness":
			s.Harness = v
		case "Name":
			s.Name = v
		case "Dir":
			s.Dir = v
		case "URL":
			s.URL = v
		case "Place":
			s.Place = v
		case "Access":
			s.Access = v
		case "Image":
			s.Image = v
		case "Repo":
			s.Repo = v
		case "StartsAgents":
			s.StartsAgents = v == "yes"
		case "Parent":
			s.Parent = v
		case "Context":
			s.Context = v
		case "Namespace":
			s.Namespace = v
		case "Runtime":
			s.Runtime = v
		case "Kubectl":
			s.Kubectl = v
		case "Kubeconfig":
			s.Kubeconfig = v
		}
	}
	return s, s.Harness != "" && s.Dir != ""
}

// AgentUnit renders the service that runs the kiosk on a plain host. The
// store is off: with a single host there is nothing to sync, and each CLI's
// credentials stay in the files it wrote. env says who may open the page.
func AgentUnit(home, self string, env ...string) string {
	var b strings.Builder
	b.WriteString("# Written by `hauth setup`. Run it again to change it.\n")
	b.WriteString("[Unit]\nDescription=hauth\nStartLimitIntervalSec=0\n\n")
	// Starting lasts until the page listens, so that a start that fails is seen.
	fmt.Fprintf(&b, "[Service]\nType=notify\nNotifyAccess=main\nWorkingDirectory=%s\n", escapeValue(home))
	fmt.Fprintf(&b, "Environment=%s\nEnvironment=HAUTH_STORE=none\n", quoteEnv("PATH="+servicePath(home)))
	for _, e := range env {
		fmt.Fprintf(&b, "Environment=%s\n", quoteEnv(e))
	}
	fmt.Fprintf(&b, "ExecStart=%s agent\nRestart=always\nRestartSec=5\nUMask=0022\n", quoteArg(self))
	// An open terminal ignores the stop signal and would hold up a restart.
	// A clone killed for memory must not take the page down with it.
	b.WriteString("KillMode=mixed\nTimeoutStopSec=15\nOOMPolicy=continue\n\n")
	b.WriteString("[Install]\nWantedBy=default.target\n")
	return b.String()
}

func servicePath(home string) string {
	return strings.Join([]string{
		filepath.Join(home, ".local", "bin"),
		"/usr/local/bin", "/usr/bin", "/bin", "/usr/local/sbin", "/usr/sbin", "/sbin",
	}, ":")
}
