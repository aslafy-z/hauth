package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/mcp"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/session"
)

const (
	maxCallers = 64    // connections per agent: each of its conversations has one
	maxCalls   = 8     // running at the same time per agent
	maxTask    = 16000 // bytes
	maxListed  = 100   // projects told at once
	keepList   = time.Minute
)

// projectList is what the sites and the disk last said, for agents that ask over
// and over.
type projectList struct {
	mu   sync.Mutex
	view kiosk.ProjectsView
	at   time.Time
}

func (l *projectList) get(ctx context.Context, a *App) kiosk.ProjectsView {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.at) < keepList {
		return l.view
	}
	// Whoever asks may go away before the end; the others still get it all.
	view := a.Projects(context.WithoutCancel(ctx), true)
	if view.Error == "" || len(view.Online) > 0 {
		l.view, l.at = view, time.Now()
	}
	return view
}

// openDoors listens for each agent that may start others, and stops listening
// for those that no longer may.
func (a *App) openDoors(ctx context.Context, list []remote.Remote) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	wanted := map[string]bool{}
	for _, r := range list {
		if !r.StartsAgents {
			continue
		}
		wanted[r.ID] = true
		if shut := a.doors[r.ID]; shut != nil {
			if _, err := os.Lstat(a.cfg.Remotes.Door(r.ID)); err == nil {
				continue
			}
			shut() // removed with the agent, which was then added again
			delete(a.doors, r.ID)
		}
		l, err := listenDoor(a.cfg.Remotes, r.ID)
		if err != nil {
			a.cfg.Logf("%s cannot start agents: %v", r.ID, err)
			continue
		}
		if a.doors == nil {
			a.doors = map[string]context.CancelFunc{}
		}
		open, shut := context.WithCancel(ctx)
		context.AfterFunc(open, func() { _ = l.Close() })
		a.doors[r.ID] = func() {
			_ = l.Close()
			shut()
		}
		go a.answerDoor(open, l, r.ID)
	}
	for id, shut := range a.doors {
		if !wanted[id] {
			shut()
			delete(a.doors, id)
		}
	}
}

func listenDoor(m *remote.Manager, id string) (net.Listener, error) {
	path := m.Door(id)
	if err := os.MkdirAll(m.DoorDir(id), 0o700); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = c.Close()
		return nil, errors.New("another hauth already answers it")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

func (a *App) answerDoor(ctx context.Context, l net.Listener, id string) {
	slots := make(chan struct{}, maxCallers)
	tools := a.doorTools(id)
	calls := make(chan struct{}, maxCalls)
	for i := range tools {
		call := tools[i].Call
		tools[i].Call = func(ctx context.Context, args json.RawMessage) (string, error) {
			select {
			case calls <- struct{}{}:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			defer func() { <-calls }()
			if err := a.cfg.Remotes.MayStart(id); err != nil {
				return "", err
			}
			return call(ctx, args)
		}
	}
	for {
		conn, err := l.Accept()
		if err != nil {
			return // closed
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		go func() {
			defer func() { <-slots }()
			defer func() { _ = conn.Close() }()
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			_ = mcp.Serve(ctx, conn, conn, "hauth", "1", tools)
		}()
	}
}

func object(required []string, properties map[string]any) map[string]any {
	o := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

func text(about string) map[string]any { return map[string]any{"type": "string", "description": about} }

// doorTools are what the agent named parent can ask for.
func (a *App) doorTools(parent string) []mcp.Tool {
	return []mcp.Tool{
		{
			Name:        "list_projects",
			Description: "List the projects on this server, and the user's on GitHub or GitLab, that an agent could work on.",
			InputSchema: object(nil, map[string]any{"search": text("Only projects whose name contains this.")}),
			Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
				var args struct {
					Search string `json:"search"`
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return "", errors.New("search must be text")
				}
				return a.projectsFor(ctx, args.Search)
			},
		},
		{
			Name: "start_agent",
			Description: "Start another Claude Code agent on a project, in its own container. The user sees it on their phone and can talk to it. " +
				"It cannot see this conversation or this project: put everything it needs in the task. " +
				fmt.Sprintf("At most %d at a time. Only use it when the user asked for other agents, or agreed to it.", remote.MaxChildren),
			InputSchema: object([]string{"project"}, map[string]any{
				"project": text("A name from list_projects, the https:// address of a repository, or a plain name for a new empty project."),
				"task":    text("What it should do, as a complete message. Without it, the agent waits for the user."),
			}),
			Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
				var args struct {
					Project string `json:"project"`
					Task    string `json:"task"`
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return "", errors.New("project and task must be text")
				}
				return a.startChild(ctx, parent, strings.TrimSpace(args.Project), strings.TrimSpace(args.Task))
			},
		},
		{
			Name:        "list_agents",
			Description: "List the agents you started, whether they run, and how far their task is.",
			InputSchema: object(nil, map[string]any{}),
			Call: func(ctx context.Context, _ json.RawMessage) (string, error) {
				return a.childrenOf(ctx, parent)
			},
		},
		{
			Name:        "stop_agent",
			Description: "Stop and remove an agent you started. Its project folder stays, with its changes.",
			InputSchema: object([]string{"id"}, map[string]any{"id": text("The id from list_agents.")}),
			Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
				var args struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(raw, &args); err != nil {
					return "", errors.New("id must be text")
				}
				ctx, cancel := detached(ctx)
				defer cancel()
				if err := a.cfg.Remotes.StopChild(ctx, parent, args.ID); err != nil {
					return "", err
				}
				a.remotesChanged()
				return "Stopped. Its project folder is still there.", nil
			},
		},
	}
}

func toJSON(v any) (string, error) {
	data, err := json.MarshalIndent(v, "", " ")
	return string(data), err
}

func (a *App) projectsFor(ctx context.Context, search string) (string, error) {
	type project struct {
		Project  string `json:"project"`
		On       string `json:"on"`
		HasAgent bool   `json:"has_agent,omitempty"`
	}
	list, err := a.cfg.Remotes.List(ctx)
	if err != nil {
		return "", err
	}
	busy := map[string]bool{}
	for _, r := range list {
		busy[r.Dir] = true
	}
	found := struct {
		Projects []project `json:"projects"`
		More     int       `json:"not_shown,omitempty"`
	}{Projects: []project{}}
	add := func(name string, p project) {
		switch {
		case !strings.Contains(strings.ToLower(name), strings.ToLower(search)):
		case len(found.Projects) >= maxListed:
			found.More++
		default:
			found.Projects = append(found.Projects, p)
		}
	}
	all := a.projects.get(ctx, a)
	for _, p := range all.Folders {
		add(p.Name, project{Project: p.Name, On: "server", HasAgent: busy[p.Dir]})
	}
	for _, p := range all.Online {
		add(p.Name, project{Project: p.Repo, On: p.Host})
	}
	return toJSON(found)
}

func (a *App) childrenOf(ctx context.Context, parent string) (string, error) {
	type child struct {
		ID      string `json:"id"`
		Project string `json:"project"`
		State   string `json:"state"`
		Task    string `json:"task,omitempty"`
		Link    string `json:"link,omitempty"`
	}
	list, err := a.cfg.Remotes.List(ctx)
	if err != nil {
		return "", err
	}
	out := []child{}
	for _, r := range list {
		if r.Parent != parent {
			continue
		}
		c := child{ID: r.ID, Project: r.Dir, State: string(r.State), Link: r.Link}
		if r.NeedsLogin {
			c.State = "waits for the user to sign in"
		} else if r.State == remote.StateRunning {
			c.Task = a.cfg.Remotes.TaskState(ctx, r.ID)
		}
		out = append(out, c)
	}
	return toJSON(out)
}

// startChild starts the agent that parent asks for, waits until it runs, and
// gives it its task.
func (a *App) startChild(ctx context.Context, parent, project, task string) (string, error) {
	switch {
	case project == "":
		return "", errors.New("which project?")
	case len(task) > maxTask:
		return "", fmt.Errorf("the task is too long (%d characters at most)", maxTask)
	case strings.ContainsRune(task, 0):
		return "", errors.New("the task holds a character that is not text")
	}
	s, err := a.cfg.Remotes.Child(parent, project)
	if err != nil {
		return "", err
	}
	id := s.ID()
	if err := a.reserve(parent); err != nil {
		return "", err
	}
	ended := make(chan session.State, 1)
	if _, err := a.prepare(ctx, s, func(state session.State) {
		a.release(parent, id, state)
		ended <- state
	}); err != nil {
		a.release(parent, "", "")
		return "", err
	}
	a.remotesChanged()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case state := <-ended:
		if state != session.StateSucceeded {
			return "", fmt.Errorf("%s could not be prepared: hauth's page tells the user why", s.Name)
		}
	}
	r, err := a.waitRunning(ctx, id)
	if err != nil {
		return "", err
	}
	told := fmt.Sprintf("Started %s on %s (id %s).", s.Name, s.Dir, id)
	if r.State != remote.StateRunning {
		return told + " It is not ready: hauth's page tells the user what it waits for." + notGiven(task), nil
	}
	if task == "" {
		return told + " It waits for the user.", nil
	}
	asks, err := a.cfg.Remotes.StartTask(ctx, id, task)
	if err != nil {
		a.cfg.Logf("task for %s: %v", id, err)
		return told + notGiven(task), nil
	}
	if asks {
		return told + " It has its task, and asks the user before sensitive actions.", nil
	}
	return told + " It has its task.", nil
}

// failedChild is an agent that could not be prepared, and the session that
// says why.
type failedChild struct{ slot, session string }

// reserve makes room for an agent that parent asked for: it is on record only
// once it is prepared, which can take minutes.
func (a *App) reserve(parent string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.cfg.Remotes.RoomFor(parent, a.preparing[parent]); err != nil {
		return err
	}
	if a.preparing == nil {
		a.preparing, a.failed = map[string]int{}, map[string]failedChild{}
	}
	a.preparing[parent]++
	return nil
}

// release gives the room back. Of the agents that could not be prepared, the
// page keeps the last one.
func (a *App) release(parent, id string, state session.State) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.preparing[parent]--; a.preparing[parent] == 0 {
		delete(a.preparing, parent)
	}
	if id == "" || state == session.StateSucceeded {
		return
	}
	if old, ok := a.failed[parent]; ok {
		delete(a.sessions, old.session)
		if a.byHarness[old.slot] == old.session {
			delete(a.byHarness, old.slot)
			delete(a.artifacts, old.slot)
		}
	}
	a.failed[parent] = failedChild{slot: id, session: a.byHarness[id]}
}

func notGiven(task string) string {
	if task == "" {
		return ""
	}
	return " It did not get its task: the user can give it."
}

// waitRunning waits until an agent takes work, or needs its user.
func (a *App) waitRunning(ctx context.Context, id string) (remote.Remote, error) {
	limit := time.After(90 * time.Second)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		list, err := a.cfg.Remotes.List(ctx)
		if err != nil {
			return remote.Remote{}, err
		}
		a.answerClaude(list)
		var found *remote.Remote
		for i := range list {
			if list[i].ID == id {
				found = &list[i]
			}
		}
		if found == nil {
			return remote.Remote{}, errors.New("the user removed it")
		}
		if found.NeedsLogin || (found.State == remote.StateRunning && !found.Starting && !found.AsksConsent) {
			if found.NeedsLogin {
				found.State = remote.StateStopped
			}
			return *found, nil
		}
		select {
		case <-ctx.Done():
			return remote.Remote{}, ctx.Err()
		case <-limit:
			found.State = remote.StateStopped
			return *found, nil
		case <-tick.C:
		}
	}
}
