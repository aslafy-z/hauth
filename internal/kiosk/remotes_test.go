package kiosk

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOwnerCheck(t *testing.T) {
	s, err := New(newStubController(), Options{Listen: "127.0.0.1:0", Owner: "me@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	s.localAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("100.64.0.9"), Mask: net.CIDRMask(32, 32)}}, nil
	}
	for _, tc := range []struct {
		name    string
		host    string
		headers map[string]string
		want    int
	}{
		{"ssh tunnel", "localhost:43117", nil, 200},
		{"owner", "box.tail.ts.net", map[string]string{"X-Forwarded-For": "100.64.0.1", "Tailscale-User-Login": "Me@example.com"}, 200},
		{"someone else", "box.tail.ts.net", map[string]string{"X-Forwarded-For": "100.64.0.2", "Tailscale-User-Login": "you@example.com"}, 403},
		{"tagged device or funnel", "box.tail.ts.net", map[string]string{"X-Forwarded-For": "100.64.0.3"}, 403},
		{"proxied with a loopback Host", "localhost", map[string]string{"X-Forwarded-For": "100.64.0.3"}, 403},
		{"rebinding", "evil.example", nil, 403},
		{"rebinding with forged headers", "evil.example", map[string]string{"X-Forwarded-For": "100.64.0.1", "Tailscale-User-Login": "me@example.com"}, 403},
		{"no address", "box.tail.ts.net", map[string]string{"Tailscale-User-Login": "me@example.com"}, 403},
		{"same name over http", "box.tail.ts.net", map[string]string{"X-Forwarded-For": "100.64.0.1", "Tailscale-User-Login": "me@example.com",
			"X-Forwarded-Proto": "https", "Origin": "http://box.tail.ts.net"}, 403},
		{"the page itself", "box.tail.ts.net", map[string]string{"X-Forwarded-For": "100.64.0.1", "Tailscale-User-Login": "me@example.com",
			"X-Forwarded-Proto": "https", "Origin": "https://box.tail.ts.net"}, 200},
		{"sandbox on this host", "box.tail.ts.net", map[string]string{"X-Forwarded-For": "100.64.0.9", "Tailscale-User-Login": "me@example.com"}, 403},
	} {
		for _, path := range []string{"/", "/api/status", "/api/remotes"} {
			req := httptest.NewRequest("GET", path, nil)
			req.Host = tc.host
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s %s: %d, want %d", tc.name, path, rec.Code, tc.want)
			}
		}
	}
}

func TestWithoutOwner(t *testing.T) {
	for _, tc := range []struct {
		local        bool
		method, host string
		path         string
		want         int
	}{
		{false, "GET", "box.example.com", "/api/status", 200},
		{false, "POST", "box.example.com", "/api/remotes/claude-x/restart", 403},
		{false, "POST", "front.example.com", "/api/remotes/claude-x/restart", 200},
		{true, "GET", "evil.example:43117", "/api/status", 403},
		{true, "GET", "localhost:8080", "/api/status", 200},
		{true, "GET", "front.example.com", "/api/status", 200},
	} {
		s, err := New(newStubController(), Options{Listen: "127.0.0.1:0", LocalOnly: tc.local, AllowedOrigins: []string{"https://front.example.com"}})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Content-Type", "application/json")
		req.Host = tc.host
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("local=%v %s %s%s: %d, want %d", tc.local, tc.method, tc.host, tc.path, rec.Code, tc.want)
		}
	}
}

// A foreign Host may sign in, as in a Coder workspace, but not type into the
// terminal of an agent.
func TestAgentSessionsNeedAKnownHost(t *testing.T) {
	s := newTestServer(t, newStubController())
	do := func(host, path, body string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if c := do("box.example.com", "/api/sessions/login-1/input", `{"text":"x"}`); c != 200 {
		t.Errorf("sign-in: %d", c)
	}
	s.agentSessions.Store("shell-1", true)
	for host, want := range map[string]int{"box.example.com": 403, "localhost:43117": 200} {
		if c := do(host, "/api/sessions/shell-1/input", `{"text":"x"}`); c != want {
			t.Errorf("%s: %d, want %d", host, c, want)
		}
	}
}

// Another site can send a form or plain text without asking first.
func TestPostsMustBeJSON(t *testing.T) {
	ctrl := newStubController()
	s := newTestServer(t, ctrl)
	for _, kind := range []string{"", "text/plain", "application/vnd.git-lfs+json"} {
		for path, body := range map[string]string{
			"/api/remotes":                      `{"harness":"claude","dir":"web","trust_folder":true}`,
			"/api/remotes/claude-x/remove?x=/a": "",
			"/api/harness/claude/logout":        "",
		} {
			req := httptest.NewRequest("POST", path, strings.NewReader(body))
			req.Host = "localhost"
			req.Header.Set("Content-Type", kind)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType || len(ctrl.remoteCalls) != 0 {
				t.Errorf("%s as %q: %d, %v", path, kind, rec.Code, ctrl.remoteCalls)
			}
		}
	}
}

// Through `tailscale serve`, a client writes the Host it likes.
func TestWithoutOwnerNoProxy(t *testing.T) {
	ctrl := newStubController()
	for name, c := range map[string]struct {
		opts   Options
		path   string
		header string
		want   int
	}{
		"direct":                   {Options{LocalOnly: true}, "/api/status", "", 200},
		"forwarded":                {Options{LocalOnly: true}, "/api/status", "X-Forwarded-For", 403},
		"tagged device":            {Options{LocalOnly: true}, "/api/projects", "Tailscale-Headers-Info", 403},
		"projects in a workspace":  {Options{}, "/api/projects", "X-Forwarded-For", 403},
		"accounts in a workspace":  {Options{}, "/api/status", "X-Forwarded-For", 200},
		"a front that was allowed": {Options{LocalOnly: true, AllowedOrigins: []string{"localhost"}}, "/api/projects", "X-Forwarded-For", 200},
	} {
		s, err := New(ctrl, c.opts)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("GET", c.path, nil)
		req.Host = "localhost"
		if c.header != "" {
			req.Header.Set(c.header, "100.64.0.9")
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: %d, want %d", name, rec.Code, c.want)
		}
	}
}

func TestRemoteRoutes(t *testing.T) {
	ctrl := newStubController()
	s := newTestServer(t, ctrl)
	post := func(path, body string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Host = "localhost"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if c := post("/api/remotes", `{"harness":"claude","dir":"web"}`); c != http.StatusBadRequest {
		t.Errorf("claude folder without trust: %d", c)
	}
	for _, r := range [][2]string{
		{"/api/remotes", `{"harness":"claude","dir":"web","trust_folder":true}`},
		{"/api/remotes/claude-x/restart", ""},
		{"/api/remotes/claude-x/stop", ""},
		{"/api/alerts", `{"address":"https://ntfy.example.com/x"}`},
		{"/api/remotes/claude-x/start", ""},
		{"/api/remotes/claude-x/session/connect", ""},
		{"/api/remotes/claude-x/allow", ""},
		{"/api/remotes/claude-x/remove", ""},
	} {
		if c := post(r[0], r[1]); c != http.StatusOK {
			t.Errorf("POST %s: %d", r[0], c)
		}
	}
	if got := strings.Join(ctrl.remoteCalls, ","); got != "add claude web,restart claude-x,stop claude-x,alerts https://ntfy.example.com/x,start claude-x,connect claude-x,allow claude-x,remove claude-x" {
		t.Errorf("calls = %q", got)
	}
}
