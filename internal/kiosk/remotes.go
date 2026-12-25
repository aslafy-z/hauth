package kiosk

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/aslafy-z/hauth/internal/remote"
)

func (s *Server) remoteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/remotes", func(w http.ResponseWriter, r *http.Request) {
		if s.refusal(r, true) != "" {
			// Its accounts still work, as in a workspace that only uses those.
			writeJSON(w, http.StatusOK, RemotesView{Remotes: []remote.Remote{}, Sessions: map[string]SessionView{},
				Unavailable: whyNoAgents(hostnameOf(r.Host))})
			return
		}
		writeJSON(w, http.StatusOK, s.ctrl.Remotes(r.Context()))
	})

	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.ctrl.Projects(r.Context(), r.URL.Query().Get("only") != "folders"))
	})
	mux.HandleFunc("GET /api/alerts", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.ctrl.Alerts())
	})
	mux.HandleFunc("POST /api/alerts", func(w http.ResponseWriter, r *http.Request) {
		var to AlertsView
		if err := decodeBody(r, &to); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.ctrl.SetAlerts(r.Context(), to.Address); err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/remotes", func(w http.ResponseWriter, r *http.Request) {
		var req RemoteRequest
		if err := decodeBody(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if req.Harness == "claude" && !req.TrustFolder {
			writeErr(w, http.StatusBadRequest, errors.New("trust the folder to let Claude work in it"))
			return
		}
		id, sessionID, err := s.ctrl.AddRemote(r.Context(), req)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "id": id})
			return
		}
		s.agentSessions.Store(sessionID, true)
		writeJSON(w, http.StatusOK, map[string]string{"id": id, "session_id": sessionID})
	})

	mux.HandleFunc("POST /api/remotes/{id}/restart", func(w http.ResponseWriter, r *http.Request) {
		if err := s.ctrl.RestartRemote(r.Context(), r.PathValue("id")); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/remotes/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		if err := s.ctrl.StopRemote(r.Context(), r.PathValue("id")); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/remotes/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		if err := s.ctrl.StartRemote(r.Context(), r.PathValue("id")); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/remotes/{id}/allow", func(w http.ResponseWriter, r *http.Request) {
		if err := s.ctrl.AllowRemote(r.Context(), r.PathValue("id")); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/remotes/{id}/remove", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Force bool `json:"force"`
		}
		if err := decodeBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.ctrl.RemoveRemote(r.Context(), r.PathValue("id"), body.Force); err != nil {
			_, kept := errors.AsType[*remote.LeftError](err)
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "can_force": kept && !body.Force})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/remotes/{id}/logout", func(w http.ResponseWriter, r *http.Request) {
		var to remote.SignIn
		if err := decodeBody(r, &to); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.ctrl.LogoutRemote(r.Context(), r.PathValue("id"), to); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /api/remotes/{id}/session/{kind}", func(w http.ResponseWriter, r *http.Request) {
		var to remote.SignIn
		if r.PathValue("kind") == "site" {
			if err := decodeBody(r, &to); err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
		}
		id, err := s.ctrl.RemoteSession(r.Context(), r.PathValue("id"), r.PathValue("kind"), to)
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		s.agentSessions.Store(id, true)
		writeJSON(w, http.StatusOK, map[string]string{"session_id": id})
	})
}

// whyNoAgents says how to have the agents on a page opened at host.
func whyNoAgents(host string) string {
	switch {
	case strings.HasSuffix(host, ".ts.net"):
		return "start hauth with --owner and your Tailscale login"
	case isLoopbackHost(host):
		return "the proxy in front of this page hides its name, have it pass the Host header on"
	}
	return fmt.Sprintf("add %q to HAUTH_ALLOWED_ORIGINS", host)
}
