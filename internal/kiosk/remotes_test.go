package kiosk

import (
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

func TestRemoteRoutes(t *testing.T) {
	ctrl := newStubController()
	s := newTestServer(t, ctrl)
	post := func(path, body string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Host = "localhost"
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
		{"/api/remotes/claude-x/session/connect", ""},
		{"/api/remotes/claude-x/remove", ""},
	} {
		if c := post(r[0], r[1]); c != http.StatusOK {
			t.Errorf("POST %s: %d", r[0], c)
		}
	}
	if got := strings.Join(ctrl.remoteCalls, ","); got != "add claude web,restart claude-x,connect claude-x,remove claude-x" {
		t.Errorf("calls = %q", got)
	}
}
