package kiosk

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// sseSnapshot is the first frame sent on /events so clients render without
// a separate status fetch.
type sseSnapshot struct {
	Type     string        `json:"type"`
	Statuses []HarnessView `json:"statuses"`
	Build    string        `json:"build"` // of the page that hauth serves now
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(v any) bool {
		data, err := json.Marshal(v)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// Before the snapshot, which takes a moment: what happens meanwhile follows it.
	events, cancel := s.ctrl.Subscribe()
	defer cancel()

	statuses := s.ctrl.Statuses(r.Context())
	if !send(sseSnapshot{Type: "snapshot", Statuses: statuses, Build: s.build}) {
		return
	}
	// Where the page shows no agents, neither do its events.
	accountsOnly := s.refusal(r, true) != ""
	ofAccounts := func(ev Event) bool {
		_, agents := s.agentSessions.Load(ev.SessionID)
		return !agents && ev.Type != "remotes_changed" &&
			(ev.Harness == "" || slices.ContainsFunc(statuses, func(h HarnessView) bool { return h.Name == ev.Harness }))
	}

	heartbeat := time.NewTicker(s.recheck)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if !s.stillIn(r) {
				return
			}
			// An event, not a comment: the page counts on hearing it.
			if !send(Event{Type: "ping"}) {
				return
			}
		case ev, ok := <-events:
			if !ok {
				return
			}
			if accountsOnly && !ofAccounts(ev) {
				continue
			}
			if !send(ev) {
				return
			}
		}
	}
}
