package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/kiosk"
	"github.com/aslafy-z/hauth/internal/remote"
	"github.com/aslafy-z/hauth/internal/session"
)

var (
	errNoRemotes = errors.New("remote control is not available here")
	errHasAgent  = errors.New("it already has an agent")
)

// containerID is the name Docker gives to a machine that was given none.
var containerID = regexp.MustCompile(`^[0-9a-f]{12}$`)

// Remotes implements kiosk.Controller.
func (a *App) Remotes(ctx context.Context) kiosk.RemotesView {
	v := kiosk.RemotesView{Remotes: []remote.Remote{}, Sessions: map[string]kiosk.SessionView{}}
	if a.cfg.Remotes == nil {
		v.Unavailable = errNoRemotes.Error()
		return v
	}
	if err := a.cfg.Remotes.Available(ctx); err != nil {
		v.Unavailable = err.Error()
		return v
	}
	a.mu.Lock()
	open := maps.Clone(a.byHarness)
	a.mu.Unlock()
	list, err := a.listForPage(ctx)
	if err != nil {
		a.cfg.Logf("list remotes: %v", err)
		v.Unavailable = "their list cannot be read: " + err.Error()
		return v
	}
	a.endRemoved(open, list)
	a.answerClaude(list)
	v.Remotes = append(v.Remotes, list...)
	if host, err := os.Hostname(); err == nil && !containerID.MatchString(host) {
		v.Host = host
	}
	v.Shared = a.cfg.Remotes.SharedLogins()
	v.Alerts = a.alerts.Address() != ""
	v.Fence = a.cfg.Remotes.RunsAgents() && a.cfg.Remotes.Fence() == nil
	v.OnePlace = a.cfg.Remotes.RunsAgents() && !v.Fence
	if err := a.cfg.Remotes.Podman(); err != nil {
		v.NoContainer = err.Error()
	}
	if err := a.cfg.Remotes.MicroVM(); err != nil {
		v.NoMicroVM = err.Error()
	}
	if a.cfg.Remotes.Unkept() {
		v.Unkept = a.cfg.Home
	}
	v.Newer = a.newerRelease()
	a.mu.Lock()
	for slot, id := range a.byHarness {
		s := a.sessions[id]
		_, isHarness := adapter.Get(slot)
		if s == nil || isHarness && s.Method().ID != "create" {
			continue
		}
		state, _ := s.State()
		sv := kiosk.SessionView{ID: id, Method: s.Method().ID, Input: s.Method().Input.String(), CLI: s.Method().CLI, Site: s.Method().Site, State: string(state)}
		if art := a.artifacts[slot]; art != nil {
			sv.URL, sv.Code, sv.Prompt = art.url, art.code, art.prompt
		}
		if sv.Method == "create" {
			sv.Title = s.Method().Title
		}
		if state == session.StateFailed {
			sv.Error = whyFailed(s, sv.URL)
		}
		v.Sessions[slot] = sv
	}
	a.mu.Unlock()
	return v
}

// endRemoved ends the sessions, of those open before the agents were listed,
// whose agent is gone. A setup has none yet, and the slot of a CLI also has the
// sign-ins to its account.
func (a *App) endRemoved(open map[string]string, list []remote.Remote) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for slot, id := range open {
		s := a.sessions[id]
		if s == nil || s.Method().ID == "create" || slices.ContainsFunc(list, func(r remote.Remote) bool { return r.ID == slot }) {
			continue
		}
		if _, ofCLI := adapter.Get(slot); ofCLI && s.Method().ID != "remote" && s.Method().ID != "update" {
			continue
		}
		s.Cancel()
		delete(a.sessions, id)
		if a.byHarness[slot] == id {
			delete(a.byHarness, slot)
			delete(a.artifacts, slot)
		}
	}
}

// Projects implements kiosk.Controller.
func (a *App) Projects(ctx context.Context, online bool) kiosk.ProjectsView {
	v := kiosk.ProjectsView{Folders: []remote.Project{}, Online: []remote.Project{}, Sites: []remote.Site{}}
	if a.cfg.Remotes == nil {
		return v
	}
	v.Folders = append(v.Folders, a.cfg.Remotes.Folders()...)
	v.Clusters = a.cfg.Remotes.Clusters(ctx)
	v.Sites = append(v.Sites, a.cfg.Remotes.Sites()...)
	if !online {
		return v
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	repos, err := a.cfg.Remotes.Online(ctx, v.Folders)
	v.Online = append(v.Online, repos...)
	if err != nil {
		v.Error = err.Error()
	}
	return v
}

// detached lets a change finish when the page that asked for it goes away, as
// it does when a phone locks.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
}

func (a *App) remotesChanged() { a.publish(kiosk.Event{Type: "remotes_changed"}) }

// AddRemote implements kiosk.Controller.
func (a *App) AddRemote(ctx context.Context, req kiosk.RemoteRequest) (string, string, error) {
	if a.cfg.Remotes == nil {
		return "", "", errNoRemotes
	}
	want := remote.Spec{Harness: req.Harness, Dir: req.Dir, Name: req.Name,
		URL: req.URL, Place: req.Place, Access: req.Access, Context: req.Context, Namespace: req.Namespace,
		StartsAgents: req.StartsAgents}
	if want.Place == remote.PlaceKubernetes {
		if err := want.FindKubectl(a.cfg.Remotes.Home()); err != nil {
			return "", "", err
		}
	}
	s, err := a.cfg.Remotes.ResolveChange(want)
	if err != nil {
		return "", "", err
	}
	if !req.Change && a.cfg.Remotes.Has(s.ID()) {
		return s.ID(), "", errHasAgent
	}
	beside := s.Place == remote.PlaceHost || s.Place == remote.PlaceFence
	if s.Place == remote.PlaceKubernetes || (beside && s.Repo == "" && !a.cfg.Remotes.NeedsInstall(s)) {
		defer a.remotesChanged()
		ctx, cancel := detached(ctx)
		defer cancel()
		id, err := a.cfg.Remotes.Add(ctx, s, io.Discard)
		return id, "", err
	}
	usable := a.cfg.Remotes.Podman
	switch s.Place {
	case remote.PlaceMicroVM:
		usable = a.cfg.Remotes.MicroVM
	case remote.PlaceFence:
		usable = a.cfg.Remotes.Fence
	case remote.PlaceHost:
		usable = func() error { return nil }
	}
	if err := usable(); err != nil {
		return "", "", err
	}
	sessionID, err := a.prepare(ctx, s, nil)
	return s.ID(), sessionID, err
}

// prepare adds an agent with our own command, in a session: installing a CLI,
// cloning or building the sandbox can take minutes, and the page shows the progress.
func (a *App) prepare(ctx context.Context, s remote.Spec, done func(session.State)) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	argv := []string{self, "remote", "add", s.Harness}
	if s.Harness == "claude" { // the others serve the whole host
		argv = append(argv, s.Dir)
	}
	argv = append(argv, "--name", s.Name, "--in", s.Place, "--access", s.Access,
		"--repo", s.Repo, "--image", s.Image, "--parent", s.Parent, "--url", s.URL, "--yes")
	if s.StartsAgents {
		argv = append(argv, "--can-start-agents")
	}
	m := adapter.Method{ID: "create", Title: s.Name, Timeout: 30 * time.Minute, Grace: 20 * time.Second, Argv: argv}
	return a.startSetup(ctx, s.ID(), m, done)
}

func (a *App) startSetup(ctx context.Context, id string, m adapter.Method, done func(session.State)) (string, error) {
	started := time.Now()
	return a.startTool(ctx, id, m, func(state session.State) {
		a.remotesChanged()
		a.tellSetup(m.Title, started, state)
		if done != nil {
			done(state)
		}
	})
}

// prepareAgain runs a setup that failed once more, with the same settings.
func (a *App) prepareAgain(ctx context.Context, id string) (string, error) {
	a.mu.Lock()
	s := a.sessions[a.byHarness[id]]
	a.mu.Unlock()
	if s == nil || s.Method().ID != "create" {
		return "", errors.New("start this agent from its project again")
	}
	return a.startSetup(ctx, id, s.Method(), nil)
}

var errorMark = regexp.MustCompile(`^\w*[eE]rror: `)

// lastWords is the last error of a command, without its marks, or else what it
// said last: some give advice after the error.
func lastWords(output []byte) string {
	last, isError := "", false
	for line := range strings.Lines(string(output)) {
		line = strings.TrimSpace(session.StripANSI(line))
		if mark := errorMark.FindString(line); mark != "" {
			last, isError = line[len(mark):], true
		} else if line != "" && !isError {
			last = line
		}
	}
	return short(last)
}

func short(text string) string {
	if r := []rune(text); len(r) > 300 {
		return string(r[:300]) + "…"
	}
	return text
}

// whyFailed is what the page says of a session that failed, or nothing for a
// terminal, which shows it. link is the address that a sign-in printed.
func whyFailed(s *session.Session, link string) string {
	switch s.Method().ID {
	case "shell", "remote":
		return ""
	case "create", "update", "install":
		return lastWords(s.Ring())
	}
	if s.TimedOut() {
		return "it took too long"
	}
	return refusal(s.Ring(), link)
}

var exitLine = regexp.MustCompile(`^(\S+ exited with|exit status) -?\d+$`)

// refusal is the last thing that a CLI said of a sign-in: neither its question,
// which the answer can follow on the same line, nor how it ended.
func refusal(output []byte, link string) string {
	last := ""
	for line := range strings.Lines(string(output)) {
		line = strings.TrimSpace(session.StripANSI(line))
		if i := strings.LastIndex(line, "> "); i >= 0 {
			line = strings.TrimSpace(line[i+2:])
		}
		line = strings.TrimPrefix(line[len(errorMark.FindString(line)):], "Couldn't log in: ")
		question := strings.HasSuffix(line, ">") || strings.HasSuffix(line, ":")
		if line == "" || question || exitLine.MatchString(line) || link != "" && strings.Contains(line, link) {
			continue
		}
		last = line
	}
	return short(last)
}

// RestartRemote implements kiosk.Controller.
func (a *App) RestartRemote(ctx context.Context, id string) error {
	if a.cfg.Remotes == nil {
		return errNoRemotes
	}
	defer a.remotesChanged()
	ctx, cancel := detached(ctx)
	defer cancel()
	a.needs.forget(id)
	return a.cfg.Remotes.Restart(ctx, id)
}

// StopRemote implements kiosk.Controller.
func (a *App) StopRemote(ctx context.Context, id string) error {
	if a.cfg.Remotes == nil {
		return errNoRemotes
	}
	defer a.remotesChanged()
	ctx, cancel := detached(ctx)
	defer cancel()
	return a.cfg.Remotes.Stop(ctx, id)
}

// StartRemote implements kiosk.Controller.
func (a *App) StartRemote(ctx context.Context, id string) error {
	if a.cfg.Remotes == nil {
		return errNoRemotes
	}
	defer a.remotesChanged()
	ctx, cancel := detached(ctx)
	defer cancel()
	a.needs.forget(id)
	return a.cfg.Remotes.Start(ctx, id)
}

// RemoveRemote implements kiosk.Controller.
func (a *App) RemoveRemote(ctx context.Context, id string, force bool) error {
	if a.cfg.Remotes == nil {
		return errNoRemotes
	}
	defer a.remotesChanged()
	ctx, cancel := detached(ctx)
	defer cancel()
	if !a.cfg.Remotes.Has(id) && a.dropSetup(id) {
		return nil
	}
	err := a.cfg.Remotes.Remove(ctx, id, force)
	if _, left := errors.AsType[*remote.LeftError](err); left && force {
		a.cfg.Logf("removed %s: %v", id, err)
		err = nil
	}
	if err != nil {
		return err
	}
	a.dropSetup(id)
	return nil
}

// dropSetup forgets a setup that ended, if there is one: the page would show it
// as an agent that failed.
func (a *App) dropSetup(slot string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.byHarness[slot]
	s := a.sessions[id]
	if s == nil || s.Method().ID != "create" {
		return false
	}
	if state, _ := s.State(); state == session.StateRunning {
		return false
	}
	delete(a.sessions, id)
	delete(a.byHarness, slot)
	delete(a.artifacts, slot)
	return true
}

// answerAgain is how long an agent whose question was answered may ask it
// again before hauth answers once more; meanwhile the page asks the user.
const answerAgain = 10 * time.Minute

// answerClaude says yes to Claude's question about Remote Control, which
// adding an agent already means, and shows the agents concerned as starting.
// One answer runs at a time: it often serves all of them.
func (a *App) answerClaude(list []remote.Remote) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range list {
		r := &list[i]
		if !r.AsksConsent || r.NeedsLogin {
			continue
		}
		if a.answering {
			r.AsksConsent, r.Starting = false, true
			continue
		}
		if time.Since(a.answered[r.ID]) < answerAgain {
			continue
		}
		if s := a.sessions[a.byHarness[r.ID]]; s != nil {
			if state, _ := s.State(); state == session.StateRunning {
				continue // the user is in its terminal
			}
		}
		if a.answered == nil {
			a.answered = map[string]time.Time{}
		}
		a.answered[r.ID] = time.Now()
		a.answering = true
		r.AsksConsent, r.Starting = false, true
		go func(id string) {
			err := a.AllowRemote(context.Background(), id)
			a.mu.Lock()
			a.answering = false
			a.mu.Unlock()
			if err != nil {
				a.cfg.Logf("allow remote control for %s: %v", id, err)
			}
			a.remotesChanged()
		}(r.ID)
	}
}

// AllowRemote implements kiosk.Controller.
func (a *App) AllowRemote(ctx context.Context, id string) error {
	if a.cfg.Remotes == nil {
		return errNoRemotes
	}
	m, err := a.cfg.Remotes.Allow(id)
	if err != nil {
		return err
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	connected := make(chan struct{}, 1)
	s, err := session.Start(ctx, id, m, session.Options{Home: a.cfg.Home, StateDir: a.cfg.StateDir, OnEvent: func(ev adapter.Event) {
		if ev.Kind == adapter.EventSuccess {
			connected <- struct{}{}
		}
	}})
	if err != nil {
		return err
	}
	select {
	case <-connected:
		s.Cancel()
	case <-s.Done():
	}
	<-s.Done()
	if err := a.cfg.Remotes.EndTool(ctx, m); err != nil {
		a.cfg.Logf("could not remove the container of %s: %v", id, err)
	}
	if state, _ := s.State(); state != session.StateSucceeded {
		return errors.New("could not start Claude: start it in a terminal to see why")
	}
	a.wakeRemotes(func(r remote.Remote) bool { return r.AsksConsent || r.ID == id })
	return nil
}

// LogoutRemote implements kiosk.Controller.
func (a *App) LogoutRemote(ctx context.Context, id string, to remote.SignIn) error {
	if a.cfg.Remotes == nil {
		return errNoRemotes
	}
	m, err := a.cfg.Remotes.Logout(id, to)
	if err != nil {
		return err
	}
	defer a.remotesChanged()
	ctx, cancel := detached(ctx)
	defer cancel()
	s, err := session.Start(ctx, id, m, session.Options{Home: a.cfg.Home, StateDir: a.cfg.StateDir})
	if err != nil {
		return err
	}
	<-s.Done()
	if err := a.cfg.Remotes.EndTool(ctx, m); err != nil {
		a.cfg.Logf("could not remove the container of %s: %v", id, err)
	}
	if state, _ := s.State(); state != session.StateSucceeded {
		return errors.New(cmp.Or(refusal(s.Ring(), ""), "could not sign out"))
	}
	return a.cfg.Remotes.LoggedOut(ctx, id, to)
}

// RemoteSession implements kiosk.Controller.
func (a *App) RemoteSession(ctx context.Context, id, kind string, to remote.SignIn) (string, error) {
	if a.cfg.Remotes == nil {
		return "", errNoRemotes
	}
	var (
		m   adapter.Method
		err error
	)
	switch kind {
	case "retry":
		return a.prepareAgain(ctx, id)
	case "connect":
		m, err = a.cfg.Remotes.Connect(id)
	case "login":
		m, err = a.cfg.Remotes.Login(id, remote.SignIn{})
	case "site":
		m, err = a.cfg.Remotes.Login(id, to)
	case "shell":
		m, err = a.cfg.Remotes.Shell(ctx, id)
	case "update":
		m, err = a.cfg.Remotes.Update(id)
	default:
		err = fmt.Errorf("unknown session kind %q", kind)
	}
	if err != nil {
		return "", err
	}
	return a.startTool(ctx, id, m, func(state session.State) {
		signedIn := kind != "shell" && kind != "update"
		if signedIn && state == session.StateSucceeded {
			a.needs.forget(id)
			a.needs.forget(sandboxes)
		}
		end, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := a.cfg.Remotes.EndTool(end, m); err != nil {
			a.cfg.Logf("could not remove the container of %s: %v", id, err)
		}
		if kind == "update" {
			if state == session.StateSucceeded {
				ctx, cancel := detached(context.Background())
				defer cancel()
				if _, err := a.cfg.Remotes.CatchUp(ctx, id); err != nil {
					a.cfg.Logf("restart %s after the update: %v", id, err)
				}
			}
			a.remotesChanged()
		}
		if signedIn {
			a.wakeRemotes(func(r remote.Remote) bool { return r.SharesLogin() || r.ID == id })
		}
	})
}

// wakeRemotes restarts matching remotes that are down, after something they
// were waiting for happened.
func (a *App) wakeRemotes(match func(remote.Remote) bool) {
	if a.cfg.Remotes == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := a.cfg.Remotes.Wake(ctx, match); err != nil {
		a.cfg.Logf("restart remotes: %v", err)
	}
	a.remotesChanged()
}

// listForPage lists the agents, and keeps how they look for the next check.
func (a *App) listForPage(ctx context.Context) ([]remote.Remote, error) {
	list, err := a.cfg.Remotes.List(ctx)
	if err == nil {
		a.mu.Lock()
		a.given[looks(list)] = true
		a.mu.Unlock()
	}
	return list, err
}

// looks is what pages show of the agents that changes on its own.
func looks(list []remote.Remote) string {
	all := make([]string, 0, len(list))
	for _, r := range list {
		all = append(all, fmt.Sprint(r.ID, r.State, r.Link, r.Starting, r.Stopping, r.Offline, r.AsksConsent))
	}
	return strings.Join(all, "\n")
}

// outdated tells whether a page may show something else than now: what the last
// check found, or what a page got since then, when an agent was away for a moment.
func (a *App) outdated(last, now string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	given := a.given
	a.given = map[string]bool{}
	delete(given, now)
	return last != now || len(given) > 0
}

const pollEvery = 15 * time.Second

// pollRemotes tells open pages when a remote changes state on its own.
func (a *App) pollRemotes(ctx context.Context) {
	if a.cfg.Remotes == nil {
		return
	}
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	// Agents can come later: the hauth before this one may still be stopping
	// them.
	for a.cfg.Remotes.Available(ctx) != nil {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
	if err := a.cfg.Remotes.EndTools(ctx); err != nil {
		a.cfg.Logf("could not remove old terminals: %v", err)
	}
	changed, cancel := a.Subscribe()
	defer cancel()
	if list, err := a.cfg.Remotes.List(ctx); err == nil {
		a.openDoors(ctx, list)
	}
	var (
		last    string
		checked bool
		alertTo string
	)
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-changed:
			if ev.Type == "remotes_changed" {
				if list, err := a.cfg.Remotes.List(ctx); err == nil {
					a.openDoors(ctx, list)
				}
			}
		case <-tick.C:
			list, err := a.cfg.Remotes.List(ctx)
			if err != nil {
				continue
			}
			a.openDoors(ctx, list)
			inCharge := a.cfg.Remotes.RunsAgents() || a.cfg.Remotes.Systemd(ctx) == nil
			if inCharge {
				a.answerClaude(list)
			}
			if to := a.alerts.Address(); to != alertTo {
				a.needs.forget("") // another phone knows nothing yet
				alertTo = to
			}
			if inCharge && alertTo != "" { // the hauth that runs the agents tells it
				for key, n := range a.needs.due(a.withLogins(ctx, list), time.Now()) {
					a.tell(n, func(arrived bool) { a.needs.settle(key, arrived) })
				}
			}
			now := looks(list)
			if !checked {
				last, checked = now, true
			}
			if a.outdated(last, now) {
				a.remotesChanged()
			}
			last = now
		}
	}
}
