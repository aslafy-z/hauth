package kiosk

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestAccessKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), "hauth", "page.key")
	key, created, err := EnsureKey(file)
	if err != nil || !created {
		t.Fatalf("first key: created %v, %v", created, err)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v, %v", info.Mode(), err)
	}
	if again, created, err := EnsureKey(file); again != key || created || err != nil {
		t.Fatalf("second start: %q, created %v, %v", again, created, err)
	}

	ctrl := newStubController()
	s, err := New(ctrl, Options{Listen: "0.0.0.0:43117", KeyFile: file})
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string, cookies []*http.Cookie, headers ...string) *http.Response {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "192.0.2.7:43117"
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Result()
	}

	guarded := [][2]string{
		{"GET", "/"}, {"GET", "/index.html"}, {"GET", "/app.js"}, {"GET", "/api/status"}, {"GET", "/api/remotes"}, {"GET", "/api/projects"},
		{"GET", "/events"}, {"GET", "/ws/sessions/sess-1"}, {"POST", "/api/remotes/claude-x/stop"}, {"POST", "/api/harness/claude/login"},
		{"GET", "//api/remotes"}, {"GET", "/open.js/../api/remotes"},
	}
	name, _ := cookieFor(key)
	forged := []*http.Cookie{{Name: name, Value: key}}
	for _, r := range guarded {
		for name, cookies := range map[string][]*http.Cookie{"no cookie": nil, "the key as a cookie": forged} {
			// Neither a loopback Host nor a proxy's headers stand for the key.
			res := do(r[0], r[1], "", cookies, "X-Forwarded-For", "127.0.0.1", "Tailscale-User-Login", "me@example.com")
			if res.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s with %s: %d", r[0], r[1], name, res.StatusCode)
			}
		}
	}
	if len(ctrl.remoteCalls) != 0 {
		t.Errorf("reached the agents: %v", ctrl.remoteCalls)
	}
	for _, path := range []string{"/healthz", "/open.js", "/style.css", "/icon.png", "/manifest.json"} {
		if res := do("GET", path, "", nil); res.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}

	if res := do("POST", "/api/open", `{"key":"nope"}`, nil); res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
		t.Errorf("wrong key: %d, %v", res.StatusCode, res.Cookies())
	}
	if res := do("POST", "/api/open", `{"key":""}`, nil); res.StatusCode != http.StatusForbidden {
		t.Errorf("empty key: %d", res.StatusCode)
	}
	for origin, secure := range map[string]bool{"https://192.0.2.7:43117": true, "http://192.0.2.7:43117": false} {
		res := do("POST", "/api/open", `{"key":"`+key+`"}`, nil, "Origin", origin)
		if res.StatusCode != http.StatusOK || len(res.Cookies()) != 1 || res.Cookies()[0].Secure != secure || strings.HasPrefix(res.Cookies()[0].Name, "__Host-") != secure {
			t.Fatalf("opened from %s: %d, %v", origin, res.StatusCode, res.Cookies())
		}
		if res := do("GET", "/api/status", "", res.Cookies()); res.StatusCode != http.StatusOK {
			t.Errorf("then, from %s: %d", origin, res.StatusCode)
		}
	}
	if res := do("POST", "/api/open", `{"key":"`+key+`"}`, nil, "Origin", "https://evil.example"); res.StatusCode != http.StatusForbidden {
		t.Errorf("from another site: %d", res.StatusCode)
	}
	if c := do("POST", "/api/open", `{"key":"`+key+`"}`, nil, "X-Forwarded-Proto", "https").Cookies(); len(c) != 1 || !c[0].Secure {
		t.Errorf("behind https: %v", c)
	}
	res := do("POST", "/api/open", `{"key":" `+strings.ToLower(key)+`"}`, nil)
	in := res.Cookies()
	if res.StatusCode != http.StatusOK || len(in) != 1 || !in[0].HttpOnly || in[0].Secure || in[0].SameSite != http.SameSiteLaxMode || strings.Contains(in[0].Value, key) {
		t.Fatalf("right key: %d, %v", res.StatusCode, in)
	}
	for _, r := range [][2]string{{"GET", "/"}, {"GET", "/api/remotes"}, {"POST", "/api/remotes/claude-x/stop"}} {
		if res := do(r[0], r[1], "", in); res.StatusCode != http.StatusOK {
			t.Errorf("%s %s once let in: %d", r[0], r[1], res.StatusCode)
		}
	}
	if res := do("POST", "/api/remotes/claude-x/stop", "", in, "Origin", "http://192.0.2.7:8080"); res.StatusCode != http.StatusForbidden {
		t.Errorf("from another port of the same host: %d", res.StatusCode)
	}

	// Another hauth on another port of this host has its own cookie.
	otherName, other := cookieFor("ANOTHERKEYOFANOTHERHAUTH")
	if res := do("GET", "/api/remotes", "", append([]*http.Cookie{{Name: otherName, Value: other}}, in...)); res.StatusCode != http.StatusOK {
		t.Errorf("next to the cookie of another hauth: %d", res.StatusCode)
	}

	// A page on another port of this host can write a cookie of that name.
	if res := do("GET", "/api/remotes", "", append([]*http.Cookie{{Name: name, Value: "x"}}, in...)); res.StatusCode != http.StatusOK {
		t.Errorf("after a bad cookie of the same name: %d", res.StatusCode)
	}

	if _, err := NewKey(file); err != nil {
		t.Fatal(err)
	}
	if res := do("GET", "/api/remotes", "", in); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("after a new key: %d", res.StatusCode)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	name, value := cookieFor("")
	empty := []*http.Cookie{{Name: name, Value: value}}
	check := func(what string) {
		res := do("GET", "/api/remotes", "", empty)
		if body, _ := io.ReadAll(res.Body); res.StatusCode != http.StatusInternalServerError || strings.Contains(string(body), file) {
			t.Errorf("%s: %d %s", what, res.StatusCode, body)
		}
		if res := do("GET", "/healthz", "", nil); res.StatusCode != http.StatusOK {
			t.Errorf("%s: health %d", what, res.StatusCode)
		}
	}
	check("empty key file")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	check("lost key file")
}

func TestAccessKeyStandsAlone(t *testing.T) {
	for name, o := range map[string]Options{"owner": {Owner: "me@example.com"}, "local-only": {LocalOnly: true}} {
		o.Listen, o.KeyFile = "192.0.2.7:43117", "/nowhere"
		if _, err := New(newStubController(), o); err == nil {
			t.Errorf("%s accepted next to a key", name)
		}
	}
}

func TestLink(t *testing.T) {
	for listen, want := range map[string]string{
		"0.0.0.0:43117":     "http://box:43117/#K",
		":8080":             "http://box:8080/#K",
		"[::]:43117":        "http://box:43117/#K",
		"127.0.0.1:43117":   "http://127.0.0.1:43117/#K",
		"192.0.2.7:43117":   "http://192.0.2.7:43117/#K",
		"[2001:db8::7]:443": "http://[2001:db8::7]:443/#K",
		"box.example.com":   "http://box.example.com:43117/#K",

		"https://hauth.example.com/": "https://hauth.example.com/#K",
		"[2001:db8::7]":              "http://[2001:db8::7]:43117/#K",
	} {
		if got := Link(listen, "box", "K"); got != want {
			t.Errorf("Link(%q) = %q, want %q", listen, got, want)
		}
	}
}

// A page that a proxy shows listens on loopback, where a key counts as soon as
// it exists.
func TestAccessKeyOnLoopback(t *testing.T) {
	file := filepath.Join(t.TempDir(), "page.key")
	s, err := New(newStubController(), Options{KeyFile: file, LocalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	get := func(host string, cookies ...*http.Cookie) int {
		req := httptest.NewRequest("GET", "/api/projects", nil)
		req.Host = host
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if got := get("127.0.0.1:43117"); got != http.StatusOK {
		t.Errorf("without a key: %d", got)
	}
	if got := get("hauth.example.com"); got != http.StatusForbidden {
		t.Errorf("without a key, from a proxy: %d", got)
	}
	key, err := NewKey(file)
	if err != nil {
		t.Fatal(err)
	}
	name, value := cookieFor(key)
	for _, host := range []string{"127.0.0.1:43117", "hauth.example.com"} {
		if got := get(host); got != http.StatusUnauthorized {
			t.Errorf("%s with a key made: %d", host, got)
		}
		if got := get(host, &http.Cookie{Name: name, Value: value}); got != http.StatusOK {
			t.Errorf("%s with the cookie: %d", host, got)
		}
	}
}

func TestEnsureKeyAtOnce(t *testing.T) {
	file := filepath.Join(t.TempDir(), "page.key")
	var wg sync.WaitGroup
	keys := make([]string, 8)
	for i := range keys {
		wg.Go(func() { keys[i], _, _ = EnsureKey(file) })
	}
	wg.Wait()
	for _, k := range keys {
		if k == "" || k != keys[0] {
			t.Fatalf("not one key: %v", keys)
		}
	}
}

// Who holds a link that was replaced is out, open pages and terminals included.
func TestNewKeyEndsOpenConnections(t *testing.T) {
	file := filepath.Join(t.TempDir(), "page.key")
	key, err := NewKey(file)
	if err != nil {
		t.Fatal(err)
	}
	ctrl := newStubController()
	ctrl.session = newStubSession(nil)
	s, err := New(ctrl, Options{KeyFile: file})
	if err != nil {
		t.Fatal(err)
	}
	s.recheck = 20 * time.Millisecond
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	name, value := cookieFor(key)
	header := http.Header{"Cookie": {name + "=" + value}}

	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/events", nil)
	req.Header = header
	events, err := http.DefaultClient.Do(req)
	if err != nil || events.StatusCode != http.StatusOK {
		t.Fatalf("events: %v, %v", events, err)
	}
	defer func() { _ = events.Body.Close() }()
	term, _, err := websocket.Dial(ctx, ts.URL+"/ws/sessions/sess-1", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = term.CloseNow() }()
	time.Sleep(3 * s.recheck)
	if err := term.Write(ctx, websocket.MessageBinary, []byte("x")); err != nil {
		t.Fatalf("closed before its time: %v", err)
	}

	if _, err := NewKey(file); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(events.Body); err != nil {
		t.Errorf("events did not end: %v", err)
	}
	for err == nil {
		_, _, err = term.Read(ctx)
	}
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("terminal ended with %v", err)
	}
}

// A client that reads nothing blocks what is written to it, not its own end.
func TestNewKeyEndsStalledTerminal(t *testing.T) {
	file := filepath.Join(t.TempDir(), "page.key")
	key, err := NewKey(file)
	if err != nil {
		t.Fatal(err)
	}
	ctrl := newStubController()
	ctrl.session = newStubSession()
	s, err := New(ctrl, Options{KeyFile: file})
	if err != nil {
		t.Fatal(err)
	}
	s.recheck, s.pong = 100*time.Millisecond, 50*time.Millisecond
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	name, value := cookieFor(key)
	term, _, err := websocket.Dial(ctx, ts.URL+"/ws/sessions/sess-1", &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {name + "=" + value}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = term.CloseNow() }()
	for blocked := false; !blocked; {
		select {
		case ctrl.session.output <- make([]byte, 1<<20):
		case <-time.After(200 * time.Millisecond):
			blocked = true
		}
	}
	if _, err := NewKey(file); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * s.recheck)
	_ = term.Write(ctx, websocket.MessageBinary, []byte("late"))
	time.Sleep(200 * time.Millisecond)
	ctrl.session.mu.Lock()
	defer ctrl.session.mu.Unlock()
	if len(ctrl.session.written) != 0 {
		t.Errorf("the old link still types: %q", ctrl.session.written)
	}
}

// Without its key, a page on loopback is only for this host again.
func TestLostKeyOnLoopbackEndsProxiedConnections(t *testing.T) {
	file := filepath.Join(t.TempDir(), "page.key")
	key, err := NewKey(file)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(newStubController(), Options{KeyFile: file, LocalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	name, value := cookieFor(key)
	still := func(host string) bool {
		req := httptest.NewRequest("GET", "/events", nil)
		req.Host = host
		req.AddCookie(&http.Cookie{Name: name, Value: value})
		return s.stillIn(req.WithContext(context.WithValue(req.Context(), letIn{}, true)))
	}
	if !still("hauth.example.com") {
		t.Error("closed with the right key")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if still("hauth.example.com") || !still("localhost") {
		t.Errorf("without the key: proxied %v, local %v", still("hauth.example.com"), still("localhost"))
	}
}
