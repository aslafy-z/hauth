package remote

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter/common"
)

const (
	stopGrace  = 25 * time.Second
	retryAfter = 15 * time.Second
	// ownerVar marks the processes of an agent, wherever they end up.
	ownerVar = "HAUTH_AGENT_OF"
)

var socketRetry = 15 * time.Second

// supervisor runs the agents where there is no systemd, as systemd would run
// their units: started with hauth, started again when they end, and taken down
// with everything they left running. They last as long as hauth does.
type supervisor struct {
	home string
	load func(id string) (job, error)
	logf func(format string, args ...any)
	wg   sync.WaitGroup

	mu    sync.Mutex
	runs  map[string]*run
	ended bool
	links func(id string) string // the link that makes an agent start with hauth
	unit  func(id string) string
	key   string // what requests from a shell have to show
}

// job is what an agent's record asks to run.
type job struct {
	name  string // of the program, for its end
	argv  []string
	dir   string
	env   []string
	retry time.Duration
}

// run is one agent from its start to its stop, retries included.
type run struct {
	ctx  context.Context
	stop context.CancelFunc
	done chan struct{}
	now  chan struct{} // ends the wait before the next try
	out  *printed

	mu    sync.Mutex
	state serviceState
}

func (r *run) set(active, sub string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = serviceState{Active: active, Sub: sub, Since: time.Now()}
}

func (r *run) current() serviceState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

func (s *supervisor) start(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return errors.New("hauth is stopping")
	}
	old := s.runs[id]
	if old != nil && old.ctx.Err() == nil {
		select {
		case old.now <- struct{}{}:
		default:
		}
		return nil
	}
	s.begin(id, old)
	return nil
}

// begin runs an agent once its previous run is over. s.mu is held.
func (s *supervisor) begin(id string, old *run) {
	ctx, stop := context.WithCancel(context.Background())
	r := &run{ctx: ctx, stop: stop, done: make(chan struct{}), now: make(chan struct{}, 1), out: &printed{}}
	if old != nil {
		r.out = old.out
	}
	r.set("activating", "start")
	if old != nil {
		select {
		case <-old.done:
		default:
			r.set("deactivating", "stop-sigterm") // the old one, still
		}
	}
	s.runs[id] = r
	s.wg.Go(func() {
		defer close(r.done)
		defer r.set("inactive", "dead")
		if old != nil {
			<-old.done
			r.set("activating", "start") // what the old one said last is not of this run
		}
		s.keep(id, r)
	})
}

// halt stops an agent and waits until it is gone.
func (s *supervisor) halt(id string) {
	s.mu.Lock()
	r := s.runs[id]
	s.mu.Unlock()
	if r != nil {
		r.stop()
		<-r.done
	}
}

func (s *supervisor) restart(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return errors.New("hauth is stopping")
	}
	old := s.runs[id]
	if old != nil {
		old.stop()
	}
	s.begin(id, old)
	return nil
}

// keep runs an agent's server again and again until it is stopped.
func (s *supervisor) keep(id string, r *run) {
	for r.ctx.Err() == nil {
		retry := retryAfter
		j, err := s.load(id)
		if err == nil {
			retry = j.retry
			err = s.once(id, j, r)
		}
		if r.ctx.Err() != nil {
			s.logf("agent %s: stopped", id)
			return
		}
		why := "it ended"
		if err != nil {
			why = err.Error()
		}
		if errors.Is(err, errNeedsSystemd) {
			retry = time.Hour // it takes another machine
		}
		s.logf("agent %s: %s, next try in %s", id, why, retry)
		if end, ok := errors.AsType[*exec.ExitError](err); ok && end.Sys().(syscall.WaitStatus).Signaled() {
			// Short of memory, for example: it had no say.
			_, _ = fmt.Fprintf(r.out, "error: %s ended by %s\n", j.name, end.Sys().(syscall.WaitStatus).Signal())
		} else if last := r.out.since(time.Time{}, 1); last != why+"\n" && r.out.since(r.current().Since, 1) == "" {
			// The server's own last words say more, when it had any.
			_, _ = io.WriteString(r.out, why+"\n")
		}
		select {
		case <-r.now: // a start while it ran asks for nothing
		default:
		}
		r.set("activating", "auto-restart")
		select {
		case <-r.ctx.Done():
		case <-r.now:
		case <-time.After(retry):
		}
	}
}

// once runs the server until it ends or is stopped.
func (s *supervisor) once(id string, j job, r *run) error {
	out := &frames{out: r.out}
	c := exec.Command(j.argv[0], j.argv[1:]...)
	c.Dir, c.Env = j.dir, append(j.env, ownerVar+"="+s.mark(id))
	c.Stdout, c.Stderr = out, out
	// Its own session: a key pressed in hauth's terminal is not for it.
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// What the server left running can hold its output open.
	c.WaitDelay = time.Second
	r.set("active", "running")
	if err := c.Start(); err != nil {
		return err
	}
	note(s.noted(id), c.Process.Pid)
	s.logf("agent %s: started", id)
	ended := make(chan error, 1)
	go func() { ended <- c.Wait() }()
	var err error
	select {
	case err = <-ended:
	case <-r.ctx.Done():
		r.set("deactivating", "stop-sigterm")
		// The server alone, so that it can close its sessions.
		_ = c.Process.Signal(syscall.SIGTERM)
		select {
		case err = <-ended:
		case <-time.After(stopGrace):
			_ = c.Process.Kill()
			err = <-ended
		}
	}
	_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	killMarked(s.mark(id))
	_ = os.Remove(s.noted(id))
	_ = out.Close()
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

func (s *supervisor) mark(id string) string { return s.home + ":" + id }

// noted is where an agent's process is written down on a system that does not
// show the mark.
func (s *supervisor) noted(id string) string {
	return filepath.Join(s.home, ".local", "share", "hauth", "running", id)
}

func (s *supervisor) do(_ context.Context, v verb, id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("no agent has the id %q: `hauth remote list` shows them", id)
	}
	switch v {
	case verbStart:
		return s.start(id)
	case verbRestart:
		return s.restart(id)
	case verbStop:
		s.halt(id)
		return nil
	case verbEnable:
		return s.enable(id)
	case verbTurnOn:
		if err := s.enable(id); err != nil {
			return err
		}
		return s.start(id)
	case verbTurnOff:
		if err := os.Remove(s.links(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		s.halt(id)
		return nil
	case verbForget:
		s.mu.Lock()
		defer s.mu.Unlock()
		if r := s.runs[id]; r != nil && r.current().Active == "inactive" {
			if _, err := os.Stat(s.unit(id)); errors.Is(err, fs.ErrNotExist) {
				delete(s.runs, id)
			}
		}
		return nil
	}
	return fmt.Errorf("unknown change %q", v)
}

func (s *supervisor) enable(id string) error {
	link := s.links(id)
	if _, err := os.Lstat(link); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	return os.Symlink(s.unit(id), link)
}

func (s *supervisor) off(_ context.Context, id string) bool {
	_, err := os.Lstat(s.links(id))
	return errors.Is(err, fs.ErrNotExist)
}

func (s *supervisor) reload(context.Context) error { return nil } // records are read at each start

func (s *supervisor) show(_ context.Context, ids []string) (map[string]serviceState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := map[string]serviceState{}
	for _, id := range ids {
		states[id] = serviceState{Active: "inactive"}
		if r := s.runs[id]; r != nil {
			states[id] = r.current()
		}
	}
	return states, nil
}

func (s *supervisor) output(_ context.Context, id string, since time.Time, lines int) string {
	s.mu.Lock()
	r := s.runs[id]
	s.mu.Unlock()
	if r == nil {
		return ""
	}
	return r.out.since(since, lines)
}

// end stops every agent.
func (s *supervisor) end() {
	s.mu.Lock()
	s.ended = true
	for _, r := range s.runs {
		r.stop()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// printed keeps the end of what a server printed.
type printed struct {
	mu    sync.Mutex
	lines []stamped
	size  int
}

type stamped struct {
	at   time.Time
	text string
}

const (
	tailLines = 2000
	tailBytes = 1 << 20
)

// Write takes whole lines, as frames gives them, save for one too long.
func (t *printed) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for line := range strings.Lines(string(p)) {
		t.lines = append(t.lines, stamped{now, line})
		t.size += len(line)
	}
	for len(t.lines) > 1 && (len(t.lines) > tailLines || t.size > tailBytes) {
		t.size -= len(t.lines[0].text)
		t.lines = t.lines[1:]
	}
	return len(p), nil
}

func (t *printed) since(when time.Time, n int) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var b strings.Builder
	for _, l := range t.lines[max(0, len(t.lines)-n):] {
		if !l.at.Before(when) {
			b.WriteString(l.text)
		}
	}
	return b.String()
}

// Supervise runs the agents in this process until ctx ends, unless systemd
// does. The channel it returns closes once they are stopped. When another hauth
// of the same user already runs them, this one takes over after it.
func (m *Manager) Supervise(ctx context.Context, logf func(string, ...any)) <-chan struct{} {
	started, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		if err := m.supervise(ctx, logf, started); err != nil {
			logf("agents: %v", err)
		}
	}()
	select {
	case <-started:
	case <-done:
	case <-time.After(2 * time.Second):
	}
	return done
}

func (m *Manager) supervise(ctx context.Context, logf func(string, ...any), started chan<- struct{}) error {
	if hasSystemd() {
		return nil
	}
	if _, err := m.systemctl(ctx, "show", "--property=Version"); err == nil {
		return nil
	}
	unlock, err := m.lockFile(ctx, "supervisor.lock")
	if ctx.Err() != nil {
		return nil // its turn never came
	}
	if err != nil {
		return err
	}
	defer unlock()
	// Codex refuses a socket directory that its group can write to.
	syscall.Umask(0o022)
	s := &supervisor{home: m.cfg.Home, load: m.job, logf: logf, runs: map[string]*run{},
		links: m.wantsPath, unit: func(id string) string { return filepath.Join(m.unitDir(), unitName(id)) }}
	specs, err := m.specs()
	if err != nil {
		return err
	}
	logf("agents: no systemd here, hauth runs them itself")
	_ = os.RemoveAll(m.fenceTmps())
	for id := range specs {
		// A hauth that was killed leaves its agents behind.
		killMarked(s.mark(id))
		killNoted(s.noted(id))
		if !s.off(ctx, id) {
			_ = s.start(id)
		}
	}
	if err := serve(ctx, m.socketPath(), s); err != nil {
		logf("agents: `hauth remote` cannot reach them from a shell yet: %v", err)
		go func() {
			for err != nil && ctx.Err() == nil {
				select {
				case <-ctx.Done():
				case <-time.After(socketRetry):
					err = serve(ctx, m.socketPath(), s)
				}
			}
		}()
	}
	m.own.Store(s)
	close(started)
	<-ctx.Done()
	logf("agents: stopping, which can take %s", stopGrace)
	s.end()
	return nil
}

// job is what the supervisor runs for an agent, read from its record.
func (m *Manager) job(id string) (job, error) {
	s, err := m.known(id)
	if err != nil {
		return job{}, err
	}
	if s.Place == PlaceFence {
		if err := m.Fence(); err != nil {
			return job{}, err
		}
		return job{name: s.Harness, argv: m.fenced(id, s.serveArgs()...), dir: s.Dir, env: os.Environ(), retry: claudeRetry}, nil
	}
	if s.Place != PlaceHost && s.Place != "" {
		return job{}, errNeedsSystemd
	}
	argv, err := m.server(s)
	if err != nil {
		return job{}, err
	}
	j := job{name: s.Harness, argv: argv, dir: s.Dir, retry: retryAfter}
	set := map[string]string{"PATH": strings.TrimSuffix(filepath.Join(m.cfg.Home, ".local", "bin")+":"+os.Getenv("PATH"), ":")}
	drop := map[string]bool{ownerVar: true}
	switch s.Harness {
	case "claude":
		j.retry = claudeRetry
		for _, name := range claudeUnset {
			drop[name] = true
		}
	case "opencode":
		env, err := m.opencodeEnv()
		if err != nil {
			return job{}, err
		}
		maps.Copy(set, env)
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if _, ok := set[name]; !ok && !drop[name] {
			j.env = append(j.env, kv)
		}
	}
	for k, v := range set {
		j.env = append(j.env, k+"="+v)
	}
	return j, nil
}

// The hauth commands of a shell reach the hauth that runs the agents through
// a socket that only their user can open. Agents in a fence are that user too:
// each request carries a key from a file that they cannot read.

const keyBeside = ".key" // added to the socket's path

func (m *Manager) socketPath() string {
	return filepath.Join(m.cfg.Home, ".local", "share", "hauth", "agents.sock")
}

type request struct {
	Key   string    `json:"key"`
	Verb  verb      `json:"verb,omitempty"`
	IDs   []string  `json:"ids,omitempty"`
	Lines int       `json:"lines,omitempty"`
	Since time.Time `json:"since,omitzero"`
}

type reply struct {
	Error  string                  `json:"error,omitempty"`
	States map[string]serviceState `json:"states,omitempty"`
	Off    bool                    `json:"off,omitempty"`
	Output string                  `json:"output,omitempty"`
}

func serve(ctx context.Context, path string, s *supervisor) error {
	// The key of the last start is as good, and needs no room on the disk.
	key, err := os.ReadFile(path + keyBeside)
	if err != nil || len(key) < 20 {
		key = []byte(rand.Text())
		if err := common.WriteFile(path+keyBeside, key, 0o600); err != nil {
			return err
		}
	}
	s.key = string(key)
	// The lock says that nobody listens there.
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	go s.accept(ctx, ln)
	return nil
}

func (s *supervisor) accept(ctx context.Context, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		switch {
		case errors.Is(err, net.ErrClosed):
			return
		case err != nil: // out of file descriptors, for example
			time.Sleep(100 * time.Millisecond)
		default:
			go s.answer(ctx, conn)
		}
	}
}

func (s *supervisor) answer(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	var req request
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&req); err != nil {
		return
	}
	var res reply
	switch {
	case s.key == "" || !hmac.Equal([]byte(req.Key), []byte(s.key)):
		res.Error = "only a shell of hauth's own user can ask this"
	case req.Verb != "" && len(req.IDs) == 1:
		if err := s.do(ctx, req.Verb, req.IDs[0]); err != nil {
			res.Error = err.Error()
		}
	case req.Lines > 0 && len(req.IDs) == 1:
		res.Output = s.output(ctx, req.IDs[0], req.Since, req.Lines)
	default:
		res.States, _ = s.show(ctx, req.IDs)
		res.Off = len(req.IDs) == 1 && s.off(ctx, req.IDs[0])
	}
	_ = json.NewEncoder(conn).Encode(res)
}

// client asks the hauth that runs the agents.
type client struct{ path string }

func (c client) ask(ctx context.Context, req request) (reply, error) {
	ctx, cancel := context.WithTimeout(ctx, stopGrace+10*time.Second)
	defer cancel()
	key, err := os.ReadFile(c.path + keyBeside)
	if err != nil {
		return reply{}, errNotServed
	}
	req.Key = string(key)
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.path)
	if err != nil {
		return reply{}, errNotServed
	}
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return reply{}, err
	}
	var res reply
	if err := json.NewDecoder(conn).Decode(&res); err != nil {
		return reply{}, fmt.Errorf("the hauth that runs the agents did not answer: %w", err)
	}
	if res.Error != "" {
		return res, errors.New(res.Error)
	}
	return res, nil
}

func (c client) answers(ctx context.Context) bool {
	_, err := c.ask(ctx, request{})
	return err == nil
}

func (c client) do(ctx context.Context, v verb, id string) error {
	_, err := c.ask(ctx, request{Verb: v, IDs: []string{id}})
	return err
}

func (c client) reload(context.Context) error { return nil }

func (c client) show(ctx context.Context, ids []string) (map[string]serviceState, error) {
	res, err := c.ask(ctx, request{IDs: ids})
	return res.States, err
}

func (c client) off(ctx context.Context, id string) bool {
	res, err := c.ask(ctx, request{IDs: []string{id}})
	return err == nil && res.Off
}

func (c client) output(ctx context.Context, id string, since time.Time, lines int) string {
	res, _ := c.ask(ctx, request{IDs: []string{id}, Lines: lines, Since: since})
	return res.Output
}
