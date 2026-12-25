package session_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/adapter/fake"
	"github.com/aslafy-z/hauth/internal/session"
)

func fakecliPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("../../testdata/fakecli/fakecli")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fakecli missing: %v", err)
	}
	return p
}

func TestSessionFakeLogin(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()
	a := fake.New(common.Config{Home: home, StateDir: stateDir}, fakecliPath(t))
	m := a.Methods()[0]

	var mu sync.Mutex
	var events []adapter.Event
	prompt := make(chan struct{}, 1)
	s, err := session.Start(context.Background(), "fake", m, session.Options{
		Home:     home,
		StateDir: stateDir,
		OnEvent: func(e adapter.Event) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
			if e.Kind == adapter.EventPrompt {
				select {
				case prompt <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-prompt:
	case <-time.After(15 * time.Second):
		t.Fatalf("no prompt detected; ring: %q", s.Ring())
	}
	if err := s.SendLine("CODE-1234"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(15 * time.Second):
		t.Fatalf("session did not finish; ring: %q", s.Ring())
	}
	state, code := s.State()
	if state != session.StateSucceeded || code != 0 {
		t.Fatalf("state=%s code=%d ring=%q", state, code, s.Ring())
	}

	cred := filepath.Join(home, ".config/fakecli/credentials.json")
	data, err := os.ReadFile(cred)
	if err != nil {
		t.Fatalf("credentials not written: %v", err)
	}
	var c struct {
		Token   string `json:"token"`
		Account string `json:"account"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if c.Token != "fake-CODE-1234" {
		t.Fatalf("token = %q", c.Token)
	}

	mu.Lock()
	defer mu.Unlock()
	var urls, codes, successes int
	for _, e := range events {
		switch e.Kind {
		case adapter.EventURL:
			urls++
			if e.URL != "https://auth.example.com/device?user=demo" {
				t.Errorf("unexpected URL %q", e.URL)
			}
		case adapter.EventCode:
			codes++
			if e.Code != "CODE-1234" {
				t.Errorf("unexpected code %q", e.Code)
			}
		case adapter.EventSuccess:
			successes++
		}
	}
	// The shim and the output regex both see the same URL; dedupe must
	// collapse them into one event.
	if urls != 1 {
		t.Errorf("url events = %d, want 1", urls)
	}
	if codes != 1 || successes == 0 {
		t.Errorf("codes=%d successes=%d", codes, successes)
	}
	if !strings.Contains(string(s.Ring()), "Login successful") {
		t.Errorf("ring missing success line: %q", s.Ring())
	}

	// After a manual login the files exist but were not restored by hauth:
	// the source must resolve to file-external.
	st, err := a.Probe(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != adapter.SourceFileExternal {
		t.Errorf("source = %v, want file-external", st.Source)
	}
	if st.Account != "demo@example.com" {
		t.Errorf("account = %q", st.Account)
	}
}

func TestSessionCancel(t *testing.T) {
	home := t.TempDir()
	m := adapter.Method{
		ID:   "sleep",
		Argv: []string{"sh", "-c", "sleep 30"},
	}
	s, err := session.Start(context.Background(), "fake", m, session.Options{Home: home, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.Cancel()
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not finish the session")
	}
	if state, _ := s.State(); state != session.StateCanceled {
		t.Fatalf("state = %s, want canceled", state)
	}
}

// Ending a CLI that is still running after it reported a login must not turn
// that login into a canceled one.
func TestSessionSuccessOutlivesCancel(t *testing.T) {
	succeeded := make(chan struct{}, 1)
	m := adapter.Method{
		ID:   "repl",
		Argv: []string{"sh", "-c", "echo 'Login successful'; sleep 60"},
		Detect: func() adapter.Detector {
			return adapter.NewLineDetector(
				adapter.Rule{Pattern: regexp.MustCompile(`Login successful`), Kind: adapter.EventSuccess, Once: true},
			)
		},
	}
	s, err := session.Start(context.Background(), "fake", m, session.Options{
		Home: t.TempDir(), StateDir: t.TempDir(),
		OnEvent: func(ev adapter.Event) {
			if ev.Kind == adapter.EventSuccess {
				succeeded <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-succeeded:
	case <-time.After(10 * time.Second):
		t.Fatal("success never detected")
	}
	s.Cancel()
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not finish the session")
	}
	if state, _ := s.State(); state != session.StateSucceeded {
		t.Fatalf("state = %s, want succeeded", state)
	}
}

func TestSessionSubscribeReplaysRing(t *testing.T) {
	home := t.TempDir()
	m := adapter.Method{ID: "echo", Argv: []string{"sh", "-c", "echo hello-ring"}}
	s, err := session.Start(context.Background(), "fake", m, session.Options{Home: home, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	ch, cancel := s.Subscribe()
	defer cancel()
	var got []byte
	for chunk := range ch {
		got = append(got, chunk...)
	}
	if !strings.Contains(string(got), "hello-ring") {
		t.Fatalf("late subscriber missed ring: %q", got)
	}
}

// The full URL of a TUI hyperlink lives only in the OSC 8 escape sequence;
// the visible text is often shortened. The session must surface the URI
// from the sequence itself.
func TestSessionOSC8URLExtraction(t *testing.T) {
	long := "https://accounts.example.com/o/oauth2/auth?access_type=offline&client_id=1071060605910-abcdef.apps.example.com&code_challenge=xyz"
	script := "printf '\\033]8;;" + long + "\\033\\\\Open this link\\033]8;;\\033\\\\ \\n'; sleep 0.3"
	m := adapter.Method{ID: "osc8", Argv: []string{"sh", "-c", script}}
	var mu sync.Mutex
	var got []string
	s, err := session.Start(context.Background(), "fake", m, session.Options{
		Home:     t.TempDir(),
		StateDir: t.TempDir(),
		OnEvent: func(e adapter.Event) {
			if e.Kind == adapter.EventURL {
				mu.Lock()
				got = append(got, e.URL)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	mu.Lock()
	defer mu.Unlock()
	for _, u := range got {
		if u == long {
			return
		}
	}
	t.Fatalf("OSC 8 URI not extracted; got %v", got)
}

// Claude prints a link that ends on a page with a code, and hands the browser
// one that ends on a port of the machine it runs on. The first works from a
// phone, whatever their order.
func TestSessionPrefersLinkThatWorksAnywhere(t *testing.T) {
	const good = "https://claude.example/authorize?state=1&redirect_uri=https%3A%2F%2Fclaude.example%2Fcode"
	const local = "https://claude.example/authorize?state=1&redirect_uri=http%3A%2F%2Flocalhost%3A40065%2Fcallback"
	print, open := "echo 'go to: "+good+"'; sleep 0.1; ", `"$BROWSER" '`+local+"'; sleep 0.1; "
	for name, c := range map[string]struct{ script, want string }{
		"printed first": {print + open, good},
		"browser first": {open + print, good},
		"only browser":  {open, local},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			last := ""
			m := adapter.Method{ID: "login", Argv: []string{"sh", "-c", c.script + "sleep 0.2"}}
			s, err := session.Start(context.Background(), "x", m, session.Options{Home: t.TempDir(), StateDir: t.TempDir(),
				OnEvent: func(ev adapter.Event) {
					if ev.Kind == adapter.EventURL {
						mu.Lock()
						last = ev.URL
						mu.Unlock()
					}
				}})
			if err != nil {
				t.Fatal(err)
			}
			<-s.Done()
			mu.Lock()
			defer mu.Unlock()
			if last != c.want {
				t.Errorf("last link %q", last)
			}
		})
	}
}

// What is typed shows at once, also when it could begin a secret.
func TestSessionEchoesEachKey(t *testing.T) {
	m := adapter.Method{ID: "shell", Argv: []string{"sh", "-c", "echo ready; cat"}}
	screen := make(chan string, 64)
	s, err := session.Start(context.Background(), "x", m, session.Options{Home: t.TempDir(), StateDir: t.TempDir(),
		OnOutput: func(p []byte) { screen <- string(p) }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Cancel(); <-s.Done() }()
	seen := ""
	wait := func(want string) {
		t.Helper()
		for !strings.HasSuffix(seen, want) {
			select {
			case p := <-screen:
				seen += p
			case <-time.After(3 * time.Second):
				t.Fatalf("%q is missing from %q", want, seen)
			}
		}
	}
	wait("ready\r\n")
	for _, key := range []string{"l", "s", " ", "g", "h"} {
		if err := s.Write(key); err != nil {
			t.Fatal(err)
		}
		wait(key)
	}
	wait("ls gh")
}

// A command with a grace period cleans up before it goes, and is killed when it
// does not go.
func TestSessionCancelWithGrace(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		cleans bool
	}{
		"cleans up": {`trap 'echo done > "$OUT"; exit 1' TERM; echo ready; while :; do sleep 0.02; done`, true},
		"stuck":     {`trap '' TERM; echo ready; while :; do sleep 0.02; done`, false},
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			m := adapter.Method{ID: "create", Argv: []string{"sh", "-c", c.script}, Env: map[string]string{"OUT": out}, Grace: 400 * time.Millisecond}
			ready := make(chan struct{})
			var once sync.Once
			s, err := session.Start(context.Background(), "x", m, session.Options{Home: t.TempDir(), StateDir: t.TempDir(),
				OnOutput: func([]byte) { once.Do(func() { close(ready) }) }})
			if err != nil {
				t.Fatal(err)
			}
			<-ready
			s.Cancel()
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("still running")
			}
			if state, _ := s.State(); state != session.StateCanceled {
				t.Errorf("state %s", state)
			}
			if _, err := os.Stat(out); (err == nil) != c.cleans {
				t.Errorf("cleaned up: %v", err == nil)
			}
		})
	}
}

func TestSessionUnset(t *testing.T) {
	t.Setenv("HAUTH_TEST_SECRET", "secret")
	t.Setenv("HAUTH_TEST_SECRET_NOT", "kept")
	home := t.TempDir()
	out := filepath.Join(home, "env")
	s, err := session.Start(context.Background(), "fake", adapter.Method{ID: "x", Unset: []string{"HAUTH_TEST_SECRET"},
		Argv: []string{"/bin/sh", "-c", `echo "${HAUTH_TEST_SECRET-unset} $HAUTH_TEST_SECRET_NOT" > "$HOME/env"`}}, session.Options{Home: home, StateDir: home})
	if err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	if got, err := os.ReadFile(out); err != nil || string(got) != "unset kept\n" {
		t.Errorf("the command saw %q, %v", got, err)
	}
}

func TestSessionIdle(t *testing.T) {
	const limit = 600 * time.Millisecond
	start := func(script string) *session.Session {
		m := adapter.Method{ID: "shell", Argv: []string{"sh", "-c", script}, Timeout: limit, Idle: true}
		s, err := session.Start(t.Context(), "x", m, session.Options{Home: t.TempDir(), StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, script := range map[string]string{
		"prints": `for i in $(seq 15); do echo $i; sleep 0.1; done; exit 0`,
		"typed":  `stty -echo; read a; read b; read c; exit 0`,
	} {
		s := start(script)
		if name == "typed" {
			for range 3 {
				time.Sleep(limit / 2)
				_ = s.Write("x\r")
			}
		}
		<-s.Done()
		if _, code := s.State(); code != 0 {
			t.Errorf("%s: closed while in use, after %q", name, s.Ring())
		}
	}
	quiet := start(`echo ready; sleep 60`)
	select {
	case <-quiet.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("still open")
	}
	if !strings.Contains(string(quiet.Ring()), "nothing happened here for 600ms") {
		t.Errorf("does not say why: %q", quiet.Ring())
	}
}
