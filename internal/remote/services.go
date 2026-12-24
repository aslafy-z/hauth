package remote

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// services keeps the agents' servers running: systemd where there is one,
// otherwise hauth itself.
type services interface {
	// show returns the state of the agents, by id.
	show(ctx context.Context, ids []string) (map[string]serviceState, error)
	do(ctx context.Context, v verb, id string) error
	// reload takes changed records into account.
	reload(ctx context.Context) error
	// off reports whether the owner stopped an agent.
	off(ctx context.Context, id string) bool
	// output returns the last lines a server printed, as it printed them. A
	// zero since means whenever.
	output(ctx context.Context, id string, since time.Time, lines int) string
}

// serviceState is a state in systemd's words.
type serviceState struct {
	Active string    `json:"active"`
	Sub    string    `json:"sub,omitempty"`
	Text   string    `json:"text,omitempty"`
	Since  time.Time `json:"since,omitzero"`
}

// verb is a change of an agent's service. None waits for the server to be up.
type verb string

const (
	verbStart   verb = "start"
	verbStop    verb = "stop" // until the next start, or boot
	verbRestart verb = "restart"
	verbEnable  verb = "enable"   // starts at boot
	verbTurnOn  verb = "turn-on"  // enable and start
	verbTurnOff verb = "turn-off" // stop, also across boots
	verbForget  verb = "forget"   // drop what is known of a stopped one
)

// systemd runs the agents as units of the user's service manager, where they
// survive a restart of hauth.
type systemd struct{ m *Manager }

var systemdVerbs = map[verb][]string{
	verbStart:   {"start", "--no-block"},
	verbStop:    {"stop"},
	verbRestart: {"restart", "--no-block"},
	verbEnable:  {"enable"},
	verbTurnOn:  {"enable", "--now", "--no-block"},
	verbTurnOff: {"disable", "--now"},
	verbForget:  {"reset-failed"},
}

func (s systemd) do(ctx context.Context, v verb, id string) error {
	args, ok := systemdVerbs[v]
	if !ok {
		return fmt.Errorf("unknown change %q", v)
	}
	_, err := s.m.systemctl(ctx, append(append([]string{}, args...), unitName(id))...)
	return err
}

func (s systemd) reload(ctx context.Context) error {
	_, err := s.m.systemctl(ctx, "daemon-reload")
	return err
}

func (s systemd) off(ctx context.Context, id string) bool {
	out, err := s.m.systemctl(ctx, "show", "--property=UnitFileState", "--value", unitName(id))
	return err == nil && strings.TrimSpace(out) == "disabled"
}

func (s systemd) show(ctx context.Context, ids []string) (map[string]serviceState, error) {
	args := []string{"show", "--timestamp=unix", "--property=Id,ActiveState,SubState,StateChangeTimestamp,StatusText"}
	for _, id := range ids {
		args = append(args, unitName(id))
	}
	out, err := s.m.systemctl(ctx, args...)
	if err != nil {
		return nil, err
	}
	states := map[string]serviceState{}
	for block := range strings.SplitSeq(strings.TrimSpace(out), "\n\n") {
		p := map[string]string{}
		for line := range strings.Lines(block) {
			k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
			p[k] = v
		}
		st := serviceState{Active: p["ActiveState"], Sub: p["SubState"], Text: p["StatusText"]}
		var unix int64
		if _, err := fmt.Sscanf(p["StateChangeTimestamp"], "@%d", &unix); err == nil {
			st.Since = time.Unix(unix, 0)
		}
		states[strings.TrimSuffix(strings.TrimPrefix(p["Id"], unitPrefix), unitSuffix)] = st
	}
	return states, nil
}

func (s systemd) output(ctx context.Context, id string, since time.Time, lines int) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"--user", "--quiet", "--no-pager", "--output=cat", fmt.Sprintf("--lines=%d", lines)}
	if !since.IsZero() {
		args = append(args, fmt.Sprintf("--since=@%d", since.Unix()))
	}
	// These two fields select what the server printed, without the messages
	// systemd and Podman log about it.
	out, _, code, err := s.m.cfg.Runner(ctx, "journalctl", append(args, "_SYSTEMD_USER_UNIT="+unitName(id), "_TRANSPORT=stdout")...)
	if err != nil || code != 0 {
		return ""
	}
	return out
}

// services finds what runs the agents here.
func (m *Manager) services(ctx context.Context) (services, error) {
	if own := m.own.Load(); own != nil {
		return own, nil
	}
	if m.onSystemd.Load() {
		return systemd{m}, nil
	}
	_, err := m.systemctl(ctx, "show", "--property=Version")
	if err == nil {
		m.onSystemd.Store(true)
		return systemd{m}, nil
	}
	if c := (client{m.socketPath()}); c.answers(ctx) {
		return c, nil
	}
	if hasSystemd() {
		return nil, fmt.Errorf("%w (%v)", ErrUnavailable, err)
	}
	return nil, errNotServed
}

// do changes one agent's service.
func (m *Manager) do(ctx context.Context, v verb, id string) error {
	s, err := m.services(ctx)
	if err != nil {
		return err
	}
	return s.do(ctx, v, id)
}

func (m *Manager) reload(ctx context.Context) error {
	s, err := m.services(ctx)
	if err != nil {
		return err
	}
	return s.reload(ctx)
}

// Systemd reports why systemd cannot run agents here, or nil.
func (m *Manager) Systemd(ctx context.Context) error {
	s, err := m.services(ctx)
	if err != nil {
		return err
	}
	if _, ok := s.(systemd); !ok {
		return ErrNoSystemd
	}
	return nil
}

// RunsAgents reports whether this process keeps the agents up itself.
func (m *Manager) RunsAgents() bool { return m.own.Load() != nil }

var systemdDir = "/run/systemd/system"

// hasSystemd reports whether systemd runs this machine; see sd_booted(3).
func hasSystemd() bool {
	info, err := os.Lstat(systemdDir)
	return err == nil && info.IsDir()
}

// wantsPath is the link that makes a service start at boot, where `systemctl
// enable` puts it: a home that moves between a server and a container keeps
// what its owner stopped.
func (m *Manager) wantsPath(id string) string {
	return filepath.Join(m.unitDir(), "default.target.wants", unitName(id))
}
