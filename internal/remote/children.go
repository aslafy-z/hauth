package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aslafy-z/hauth/internal/adapter/gh"
	"github.com/aslafy-z/hauth/internal/adapter/glab"
)

// An agent may be allowed to start others. It asks through a socket that only
// its own container has, so who asks is known without a secret, and every rule
// is checked here, on the host.

const (
	// MaxChildren bounds how many agents one agent has at a time.
	MaxChildren = 5
	// DoorPath is where the socket is inside the container.
	DoorPath = doorMount + "/" + doorFile

	doorMount = "/run/hauth"
	doorFile  = "agents.sock"
)

// DoorDir is the host's side of an agent's socket. Its name is short because
// a socket's path is limited to 107 characters.
func (m *Manager) DoorDir(id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(m.cfg.Home, ".local", "share", "hauth", "doors", hex.EncodeToString(sum[:6]))
}

// Door is the socket an agent's requests come through.
func (m *Manager) Door(id string) string { return filepath.Join(m.DoorDir(id), doorFile) }

var newProject = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// parentOf returns an agent that may start others.
func (m *Manager) parentOf(id string) (Spec, error) {
	p, err := m.known(id)
	if err != nil {
		return p, err
	}
	if !p.StartsAgents {
		return p, errors.New("this agent may not start others: its owner can allow it on hauth's page")
	}
	return p, nil
}

// MayStart reports why an agent may not start others, or nil.
func (m *Manager) MayStart(id string) error {
	_, err := m.parentOf(id)
	return err
}

// RoomFor reports why parent cannot have one more agent, or nil. coming are
// those being prepared, which are not on record yet.
func (m *Manager) RoomFor(parent string, coming int) error {
	if _, err := m.parentOf(parent); err != nil {
		return err
	}
	specs, err := m.specs()
	if err != nil {
		return err
	}
	children := coming
	for _, s := range specs {
		if s.Parent == parent {
			children++
		}
	}
	if children >= MaxChildren {
		return fmt.Errorf("this agent already has %d others: stop one first", children)
	}
	return nil
}

// Child is the agent that parent asks for: on a project the owner could pick
// on the page, or a new one, with the parent's own rights and never the right
// to start others.
func (m *Manager) Child(parent, project string) (Spec, error) {
	if err := m.RoomFor(parent, 0); err != nil {
		return Spec{}, err
	}
	p, err := m.known(parent)
	if err != nil {
		return Spec{}, err
	}
	dir := project
	if !strings.Contains(project, "://") {
		if dir, err = m.projectNamed(project); err != nil {
			return Spec{}, err
		}
	} else if err := m.mayDownload(project); err != nil {
		return Spec{}, err
	}
	s, err := m.Resolve(Spec{Harness: "claude", Dir: dir, Place: p.Place, Access: p.Access, Image: p.Image, Parent: parent})
	if err != nil {
		return Spec{}, err
	}
	if _, err := m.known(s.ID()); err == nil {
		return Spec{}, fmt.Errorf("%s already has an agent", s.Name)
	}
	if s.sandboxed() && s.Repo == "" && m.runsOnHost(s.Dir) {
		return Spec{}, fmt.Errorf("this server itself uses files of %s: only the user can start an agent there, on hauth's page", s.Name)
	}
	return s, nil
}

// runsOnHost reports whether the user's own shell or tools read files of a
// folder, as with a repository of dotfiles: whoever writes there has the host.
func (m *Manager) runsOnHost(dir string) bool {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false // a new project
	}
	inside := func(path string) bool {
		real, err := filepath.EvalSymlinks(path)
		return err == nil && (real == dir || strings.HasPrefix(real, dir+string(filepath.Separator)))
	}
	if inside(m.cfg.Self) {
		return true
	}
	for _, pattern := range []string{".*", ".config/*", ".config/systemd/user/*", ".local/bin/*", ".ssh/*", "bin/*"} {
		found, _ := filepath.Glob(filepath.Join(m.cfg.Home, pattern))
		if slices.ContainsFunc(found, inside) {
			return true
		}
	}
	return false
}

// mayDownload limits where an agent can have hauth download from: that runs on
// the host, which reaches more than the sandbox that asks for it.
func (m *Manager) mayDownload(repo string) error {
	u, err := parseRepo(repo)
	if err != nil {
		return err
	}
	allowed := []string{gh.DefaultHost, glab.DefaultHost}
	for _, s := range m.Sites() {
		allowed = append(allowed, s.Host)
	}
	if slices.Contains(allowed, strings.ToLower(u.Host)) {
		return nil
	}
	return fmt.Errorf("only repositories of %s can be downloaded for an agent: the user can add others on hauth's page", strings.Join(slices.Compact(slices.Sorted(slices.Values(allowed))), ", "))
}

// settleChild checks a new child again at the moment it is recorded: its
// parent may have changed while it was being prepared.
func (m *Manager) settleChild(s Spec) (Spec, error) {
	if err := m.RoomFor(s.Parent, 0); err != nil {
		return s, err
	}
	parent, err := m.known(s.Parent)
	if err != nil {
		return s, err
	}
	if s.Place != parent.Place {
		return s, errors.New("the agent that asked for this one runs elsewhere")
	}
	if parent.Access != AccessFull {
		s.Access = parent.Access
	}
	return s, nil
}

// projectNamed finds a project by the name the page shows, or returns the
// folder of a new one.
func (m *Manager) projectNamed(name string) (string, error) {
	var found []Project
	for _, f := range m.Folders() {
		if f.Name == name || f.Dir == name {
			return f.Dir, nil
		}
		if filepath.Base(f.Dir) == name {
			found = append(found, f)
		}
	}
	switch {
	case len(found) == 1:
		return found[0].Dir, nil
	case len(found) > 1:
		return "", fmt.Errorf("several projects are named %s: use the full name, as in %s", name, found[0].Name)
	case !newProject.MatchString(name):
		return "", fmt.Errorf("no project is named %q: use a name from list_projects, an https:// repository, or a plain name for a new one", name)
	}
	dir := filepath.Join(m.cfg.Home, "projects", name)
	if _, err := os.Lstat(dir); err == nil {
		return "", fmt.Errorf("%s is not a project", name)
	}
	return dir, nil
}

// StopChild removes an agent that parent started.
func (m *Manager) StopChild(ctx context.Context, parent, id string) error {
	if _, err := m.parentOf(parent); err != nil {
		return err
	}
	if s, err := m.known(id); err != nil || s.Parent != parent {
		return errors.New("you did not start an agent with this id")
	}
	return m.Remove(ctx, id, false)
}

const disclaimer = "disclaimer" // Claude's word for the one-time warning about never asking

// StartTask gives a running agent something to do, in a conversation of its
// own that shows on the phone. Claude only starts one that never asks once its
// user has accepted a warning; until then this one asks.
func (m *Manager) StartTask(ctx context.Context, id, task string) (asks bool, err error) {
	s, err := m.known(id)
	if err != nil {
		return false, err
	}
	if s.Place != PlaceContainer || s.Harness != "claude" {
		return false, errors.New("a task needs a Claude agent in a container")
	}
	run := func(mode ...string) (string, error) {
		args := append([]string{"exec", "--workdir", s.Dir, containerName(id), "claude", "--bg", "--remote-control", s.Name}, mode...)
		out, stderr, code, err := m.cfg.Runner(ctx, "podman", append(args, "--", task)...)
		if err == nil && code != 0 {
			err = errors.New("it did not take the task")
		}
		return out + stderr, err
	}
	if s.Access != AccessFull {
		_, err := run()
		return true, err
	}
	said, err := run("--permission-mode", "bypassPermissions")
	if err != nil && strings.Contains(said, disclaimer) {
		_, err = run("--permission-mode", "acceptEdits")
		return true, err
	}
	return false, err
}

// TaskState says how far the last task of an agent is, in Claude's own word,
// or nothing.
func (m *Manager) TaskState(ctx context.Context, id string) string {
	out, _, code, err := m.cfg.Runner(ctx, "podman", "exec", containerName(id), "claude", "agents", "--json", "--all")
	if err != nil || code != 0 {
		return ""
	}
	var sessions []struct {
		Kind      string `json:"kind"`
		State     string `json:"state"`
		Status    string `json:"status"`
		StartedAt int64  `json:"startedAt"`
	}
	if json.Unmarshal([]byte(out), &sessions) != nil {
		return ""
	}
	state, latest := "", int64(-1)
	for _, c := range sessions {
		if c.Kind == "background" && c.StartedAt > latest {
			if latest, state = c.StartedAt, c.State; state == "" {
				state = c.Status
			}
		}
	}
	if !taskWord.MatchString(state) {
		return ""
	}
	return state
}

var taskWord = regexp.MustCompile(`^[a-z_-]{1,24}$`)
