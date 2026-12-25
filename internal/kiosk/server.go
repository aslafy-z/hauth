// Package kiosk serves the loopback UI: status per harness, login flows,
// and a terminal panel over WebSocket.
//
// On loopback, the kiosk has no authentication of its own: it relies on
// whatever fronts it (a Coder app with owner-only sharing, an SSH tunnel,
// Tailscale serve) to control who can reach it. Listening anywhere else takes
// an access key, which every browser has to show once. A same-origin check
// on the Origin header stops a hostile web page in the user's browser from
// driving it cross-origin, without requiring the fronting hostname to be
// configured.
package kiosk

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

//go:embed all:static
var staticFS embed.FS

// Options configures the kiosk server.
type Options struct {
	// Listen is the address to bind. One that is not loopback takes a key.
	Listen string
	// KeyFile holds the access key that browsers must show. On loopback the
	// page does without as long as the file does not exist. The key stands for
	// the checks of Owner, which cannot be used with it, and of LocalOnly.
	KeyFile string
	// AllowedOrigins lists extra origins (or bare hosts) accepted even
	// when they differ from the request's Host. Same-origin requests are
	// always accepted, so proxied apps and SSH tunnels work without
	// configuration; this is only for fronts where the page is served from
	// a different host than the kiosk API.
	AllowedOrigins []string
	// Owner, when set, is the only Tailscale login allowed in through
	// `tailscale serve`. Direct loopback requests (SSH tunnel) still pass.
	Owner string
	// LocalOnly refuses any Host that is neither loopback nor allowed, for
	// hosts where no proxy stands in front. It stops DNS rebinding.
	LocalOnly bool
}

// DefaultListen is the kiosk's default bind address.
const DefaultListen = "127.0.0.1:43117"

// Server is the kiosk HTTP server.
type Server struct {
	ctrl         Controller
	listen       string
	allowedHosts map[string]bool
	owner        string
	localOnly    bool
	keyFile      string
	loopback     bool
	// recheck is how often a connection that stays open is checked again.
	recheck time.Duration
	// pong is how long a terminal has to answer a ping, less than recheck.
	pong time.Duration
	// frameAncestors is the policy that keeps other sites from framing the
	// page and borrowing its owner's clicks.
	frameAncestors string
	build          string // of the page's files
	localAddrs     func() ([]net.Addr, error)
	agentSessions  sync.Map // ids of the sessions opened for agents
	httpSrv        *http.Server
	ln             net.Listener
}

// New validates options and builds the server. It returns an error if the
// listen address is not loopback and there is no access key.
func New(ctrl Controller, opts Options) (*Server, error) {
	listen := opts.Listen
	if listen == "" {
		listen = DefaultListen
	}
	loopback, err := IsLoopback(listen)
	switch {
	case err != nil:
		return nil, err
	case !loopback && (opts.Owner != "" || opts.LocalOnly):
		return nil, fmt.Errorf("listen address %q takes an access key, which does not go with an owner or local-only", listen)
	case !loopback && opts.KeyFile == "":
		return nil, fmt.Errorf("listen address %q is not loopback: it takes an access key", listen)
	case opts.KeyFile != "" && opts.Owner != "":
		return nil, errors.New("the page checks an access key or its owner's Tailscale login, not both")
	}
	allowed := map[string]bool{}
	frames := "frame-ancestors 'self'"
	for _, o := range opts.AllowedOrigins {
		if h := hostnameOf(o); h != "" {
			allowed[h] = true
			frames += " " + h + ":*"
		}
	}
	s := &Server{ctrl: ctrl, listen: listen, allowedHosts: allowed, owner: opts.Owner, localOnly: opts.LocalOnly, keyFile: opts.KeyFile,
		loopback: loopback, recheck: 25 * time.Second, pong: 10 * time.Second, frameAncestors: frames, localAddrs: net.InterfaceAddrs}
	s.httpSrv = &http.Server{
		Handler:           s.checkOriginHost(s.checkAccess(s.routes())),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s, nil
}

// Handler exposes the full middleware-wrapped handler, mainly for tests.
func (s *Server) Handler() http.Handler { return s.httpSrv.Handler }

// Listen takes the address. From then on, a browser that connects waits for
// Serve.
func (s *Server) Listen() (err error) {
	s.ln, err = net.Listen("tcp", s.listen)
	return err
}

// Serve answers, after Listen, until ctx is canceled, then shuts down
// gracefully.
func (s *Server) Serve(ctx context.Context) error {
	errc := make(chan error, 1)
	go func() { errc <- s.httpSrv.Serve(s.ln) }()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.httpSrv.Shutdown(shutCtx)
		return nil
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// Addr returns the configured listen address.
func (s *Server) Addr() string { return s.listen }

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	page, build := assets(static)
	s.build = build
	mux.Handle("GET /", page)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})

	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.ctrl.Statuses(r.Context()))
	})

	mux.HandleFunc("POST /api/harness/{name}/check", func(w http.ResponseWriter, r *http.Request) {
		view, err := s.ctrl.Check(r.Context(), r.PathValue("name"), r.URL.Query().Get("force") == "1")
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})

	mux.HandleFunc("POST /api/harness/{name}/login", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Host   string `json:"host"`
			Method string `json:"method"`
		}
		if err := decodeBody(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		id, err := s.ctrl.StartLogin(r.Context(), r.PathValue("name"), body.Host, body.Method)
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"session_id": id})
	})

	mux.HandleFunc("POST /api/harness/{name}/logout", func(w http.ResponseWriter, r *http.Request) {
		if err := s.ctrl.Logout(r.Context(), r.PathValue("name")); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/harness/{name}/hosts/{host}/logout", func(w http.ResponseWriter, r *http.Request) {
		if err := s.ctrl.LogoutHost(r.Context(), r.PathValue("name"), r.PathValue("host")); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/harness/{name}/relogin", func(w http.ResponseWriter, r *http.Request) {
		id, err := s.ctrl.Relogin(r.Context(), r.PathValue("name"))
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"session_id": id})
	})

	mux.HandleFunc("POST /api/harness/{name}/install", func(w http.ResponseWriter, r *http.Request) {
		id, err := s.ctrl.Install(r.Context(), r.PathValue("name"))
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"session_id": id})
	})

	mux.HandleFunc("POST /api/harness/{name}/adopt", func(w http.ResponseWriter, r *http.Request) {
		if err := s.ctrl.Adopt(r.Context(), r.PathValue("name")); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	s.remoteRoutes(mux)

	mux.HandleFunc("POST /api/sessions/{id}/input", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		if err := decodeBody(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.ctrl.SendInput(r.Context(), r.PathValue("id"), body.Text); err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/sessions/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := s.ctrl.CancelSession(r.Context(), r.PathValue("id")); err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /events", s.handleSSE)
	mux.HandleFunc("GET /ws/sessions/{id}", s.handleSessionWS)

	return mux
}

// checkAccess asks for the access key where there is one. Elsewhere it admits
// only the configured owner when requests come through a proxy.
//
// `tailscale serve` adds X-Forwarded-For to everything it forwards and
// replaces any Tailscale-User-Login sent by the client. That holds for the
// names Tailscale serves only: through DNS rebinding, a page of another site
// can reach the port itself and send any header, but under its own Host.
//
// The host's own Tailscale address carries its owner's login too, and
// sandboxes on the host can reach it, so what comes from there is refused.
//
// Without an owner, starting and entering agents still takes a loopback or
// allowed Host: these requests run commands on the host. A client can write
// any Host through a proxy that passes it on, as `tailscale serve` does, so
// loopback only counts for requests that no proxy marked as its own.
func (s *Server) checkAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, err := s.key()
		if err != nil || key != "" {
			switch r.URL.Path {
			case "/healthz", "/open.html", "/open.js", "/style.css", "/icon.png", "/manifest.json": // nothing to hide
				next.ServeHTTP(w, r)
				return
			}
			if err != nil {
				writeErr(w, http.StatusInternalServerError, errors.New("the access key is lost: `hauth link --new` makes one"))
				return
			}
			s.checkKey(w, r, key, next)
			return
		}
		if refusal := s.refusal(r, s.reachesAgents(r)); refusal != "" {
			writeErr(w, http.StatusForbidden, errors.New(refusal))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// refusal says why a request may not pass, or nothing. agents is set for one
// that reaches them.
func (s *Server) refusal(r *http.Request, agents bool) string {
	host, login, forwarded := hostnameOf(r.Host), r.Header.Get("Tailscale-User-Login"), r.Header.Values("X-Forwarded-For")
	switch {
	case r.Context().Value(letIn{}) != nil:
		// The key was checked. Rebinding a name brings no cookie along.
	case s.owner == "":
		direct := isLoopbackHost(host) && !proxied(r)
		if (s.localOnly || agents) && !direct && !s.allowedHosts[host] {
			return fmt.Sprintf("open the page through localhost, over SSH for example. Through Tailscale, first run `hauth setup --owner <Tailscale login>`. For another proxy, add %q to HAUTH_ALLOWED_ORIGINS", host)
		}
	case login == "" && len(forwarded) == 0 && isLoopbackHost(host):
		// The host itself, or an SSH tunnel.
	case !strings.HasSuffix(host, ".ts.net") && !s.allowedHosts[host]:
		return fmt.Sprintf("%q is not a Tailscale name of this host", host)
	case !strings.EqualFold(login, s.owner):
		return "this page belongs to another user"
	case len(forwarded) == 0 || s.fromThisHost(forwarded):
		return "on this host, open the page through localhost"
	}
	return ""
}

// proxied reports whether a request came through a proxy that says so.
func proxied(r *http.Request) bool {
	for name := range r.Header {
		if name == "Forwarded" || strings.HasPrefix(name, "X-Forwarded-") || strings.HasPrefix(name, "Tailscale-") {
			return true
		}
	}
	return false
}

// reachesAgents reports whether a request starts an agent, enters one, or
// tells what is on the host, or has it write to an address.
func (s *Server) reachesAgents(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/api/remotes") {
		return r.Method != http.MethodGet
	}
	if r.URL.Path == "/api/projects" || r.URL.Path == "/api/alerts" {
		return true
	}
	for _, prefix := range []string{"/ws/sessions/", "/api/sessions/"} {
		if rest, ok := strings.CutPrefix(r.URL.Path, prefix); ok {
			id, _, _ := strings.Cut(rest, "/")
			_, agents := s.agentSessions.Load(id)
			return agents
		}
	}
	return false
}

// fromThisHost reports whether a forwarded request started on this machine.
func (s *Server) fromThisHost(forwarded []string) bool {
	addrs, err := s.localAddrs()
	if err != nil {
		return true
	}
	for part := range strings.SplitSeq(strings.Join(forwarded, ","), ",") {
		ip := net.ParseIP(strings.TrimSpace(part))
		if ip == nil {
			return true
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return true
			}
		}
	}
	return false
}

// checkOriginHost enforces a same-origin policy: when a browser sends an
// Origin header its host and port must match the request's Host, or be
// explicitly allowed. This stops cross-origin requests from other sites, and
// from other ports of localhost, where a tunnel may show what an agent serves,
// without the deployer having to configure the fronting hostname; proxied
// fronts like Coder subdomain apps work out of the box because the page and
// its API calls share one host. Requests without an Origin header pass: the
// fronting proxy is the authentication boundary, and non-browser clients
// have no origin to check.
func (s *Server) checkOriginHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", s.frameAncestors)
		if origin := r.Header.Get("Origin"); origin != "" {
			// tailscale serve can publish what an agent serves over plain http
			// under the same name as the kiosk.
			proto := r.Header.Get("X-Forwarded-Proto")
			downgraded := s.owner != "" && proto != "" && !strings.HasPrefix(origin, proto+"://")
			if (downgraded || !s.sameHost(origin, r.Host)) && !s.allowedHosts[hostnameOf(origin)] {
				writeErr(w, http.StatusForbidden, fmt.Errorf("origin %q does not match host %q. A proxy in front of hauth has to pass the Host header on, port included", origin, r.Host))
				return
			}
		}
		// A page of another site can only send this type after a preflight,
		// which the kiosk never grants. Tools that post to an address found in
		// a repository, like git-lfs, send another type.
		if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); r.Method == http.MethodPost && t != "application/json" {
			writeErr(w, http.StatusUnsupportedMediaType, errors.New("requests must be application/json"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sameHost compares an origin with a Host header, port included. Some proxies
// drop the port from Host; that passes, except where none stands in front or
// it is Tailscale, which keeps the port.
func (s *Server) sameHost(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if _, _, err := net.SplitHostPort(host); err != nil && s.owner == "" && !s.localOnly && !isLoopbackHost(host) && !strings.HasSuffix(strings.ToLower(host), ".ts.net") {
		return strings.EqualFold(u.Hostname(), hostnameOf(host))
	}
	port := map[string]string{"http": ":80", "https": ":443"}[u.Scheme]
	return strings.EqualFold(strings.TrimSuffix(u.Host, port), strings.TrimSuffix(host, port))
}

// hostnameOf extracts a lowercase hostname from an origin URL, a host:port
// pair, or a bare host.
func hostnameOf(entry string) string {
	e := strings.TrimSpace(entry)
	if strings.Contains(e, "://") {
		u, err := url.Parse(e)
		if err != nil {
			return ""
		}
		e = u.Host
	}
	if h, _, err := net.SplitHostPort(e); err == nil {
		e = h
	}
	return strings.ToLower(strings.Trim(e, "[]"))
}

func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// IsLoopback reports whether only this host can reach a listen address.
func IsLoopback(listen string) (bool, error) {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false, fmt.Errorf("invalid listen address %q: %w", listen, err)
	}
	if host == "" {
		return false, nil // all interfaces
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback(), nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return false, fmt.Errorf("cannot resolve listen host %q: %w", host, err)
	}
	for _, ip := range ips {
		if !ip.IsLoopback() {
			return false, nil
		}
	}
	return true, nil
}

func decodeBody(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid request body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
