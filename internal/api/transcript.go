// transcript.go holds transcript.

package api

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// transcript streams the events of a task, one JSON document on each line.
//
// With follow=1 the answer stays open while a run writes the transcript, and each event is sent as it happens.
func (s *Server) transcript(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the task id must be a number"})
		return
	}
	if _, ok := s.Store.Get(id); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
		return
	}
	after := 0
	if raw := r.URL.Query().Get("after"); raw != "" {
		if after, err = strconv.Atoi(raw); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "after must be a number"})
			return
		}
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	send := func(e transcript.Event) error {
		if err := enc.Encode(e); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	if r.URL.Query().Get("follow") != "" {
		// The headers go out now, so a client sees the open stream before the first event.
		if flusher != nil {
			flusher.Flush()
		}
		_ = s.Logs.Follow(r.Context(), id, after, send)
		return
	}
	events, err := s.Logs.Read(id, after)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	for _, e := range events {
		if send(e) != nil {
			return
		}
	}
}
