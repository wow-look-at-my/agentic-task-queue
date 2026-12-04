// Package api is the HTTP interface of the daemon for people and other services. The queue, the live transcripts, the review branches and the web page.
package api

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gitstore"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
	"github.com/wow-look-at-my/agentic-task-queue/internal/runner"
	"github.com/wow-look-at-my/agentic-task-queue/internal/source"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

//go:embed web
var web embed.FS

// Loop is the part of the runner the API controls.
type Loop interface {
	Status() runner.Status
	Pause()
	Resume()
	Cancel(id int) bool
}

// Server holds what the handlers need.
type Server struct {
	Cfg     *config.Config
	Store   *queue.Store
	Loop    Loop
	Logs    *transcript.Registry
	Git     *gitstore.Store
	Sources []*source.Poller
}

// httpError is an error that knows its status code.
type httpError struct {
	code    int
	message string
}

func (e *httpError) Error() string { return e.message }

func fail(code int, message string) error { return &httpError{code: code, message: message} }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// handle turns a function that returns a value or an error into a handler.
func handle(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		if err == nil {
			writeJSON(w, http.StatusOK, v)
			return
		}
		code := http.StatusInternalServerError
		var he *httpError
		switch {
		case errors.As(err, &he):
			code = he.code
		case errors.Is(err, queue.ErrNotFound):
			code = http.StatusNotFound
		case errors.Is(err, queue.ErrRunning):
			code = http.StatusConflict
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
	}
}

// decode reads a JSON body. An unknown field is an error, so a typing error cannot pass in silence.
func decode(r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 4<<20))
	if err != nil {
		return fail(http.StatusBadRequest, "cannot read the body: "+err.Error())
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fail(http.StatusBadRequest, "the body is not the expected JSON: "+err.Error())
	}
	return nil
}

func taskID(r *http.Request) (int, error) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return 0, fail(http.StatusBadRequest, "the task id must be a number")
	}
	return id, nil
}

// authorized checks the token of a request. A git client sends it as the password of basic authentication.
func (s *Server) authorized(r *http.Request) bool {
	want := s.Cfg.API.Token
	if want == "" {
		return true
	}
	got, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if _, password, ok := r.BasicAuth(); ok {
		got = password
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// Handler returns the handler of the whole interface.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", handle(s.status))
	mux.HandleFunc("POST /api/pause", handle(func(*http.Request) (any, error) {
		s.Loop.Pause()
		return s.Loop.Status(), nil
	}))
	mux.HandleFunc("POST /api/resume", handle(func(*http.Request) (any, error) {
		s.Loop.Resume()
		return s.Loop.Status(), nil
	}))
	mux.HandleFunc("GET /api/tasks", handle(s.list))
	mux.HandleFunc("POST /api/tasks", handle(s.add))
	mux.HandleFunc("GET /api/tasks/{id}", handle(s.get))
	mux.HandleFunc("PATCH /api/tasks/{id}", handle(s.edit))
	mux.HandleFunc("DELETE /api/tasks/{id}", handle(s.remove))
	mux.HandleFunc("POST /api/tasks/{id}/cancel", handle(s.cancel))
	mux.HandleFunc("POST /api/tasks/{id}/retry", handle(s.retry))
	mux.HandleFunc("POST /api/tasks/{id}/top", handle(s.move(true)))
	mux.HandleFunc("POST /api/tasks/{id}/bottom", handle(s.move(false)))
	mux.HandleFunc("GET /api/tasks/{id}/review", handle(s.review))
	mux.HandleFunc("GET /api/tasks/{id}/diff", handle(s.diff))
	mux.HandleFunc("GET /api/tasks/{id}/transcript", s.transcript)

	var repos []string
	for _, repo := range s.Cfg.Repos {
		repos = append(repos, repo.Name)
	}
	mux.Handle("/git/", http.StripPrefix("/git", s.Git.Handler(gitstore.Access{Read: repos, ShowAll: true})))

	// The embedded directory always exists, so this cannot fail.
	pages, _ := fs.Sub(web, "web")
	mux.Handle("/", http.FileServerFS(pages))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		guarded := strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/git/")
		if guarded && !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="agentic-task-queue"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "the token is missing or wrong"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// statusView is the answer of GET /api/status.
type statusView struct {
	Runner  runner.Status   `json:"runner"`
	Sources []source.Status `json:"sources"`
	Counts  map[string]int  `json:"counts"`
	// Repos and Agents name what a new task can use.
	Repos        []string `json:"repos"`
	Agents       []string `json:"agents"`
	DefaultAgent string   `json:"default_agent"`
}

func (s *Server) status(*http.Request) (any, error) {
	view := statusView{Runner: s.Loop.Status(), Sources: []source.Status{}, Counts: map[string]int{}}
	for _, p := range s.Sources {
		view.Sources = append(view.Sources, p.Status())
	}
	for _, t := range s.Store.List() {
		view.Counts[string(t.Status)]++
	}
	for _, repo := range s.Cfg.Repos {
		view.Repos = append(view.Repos, repo.Name)
	}
	for _, agent := range s.Cfg.Agents {
		view.Agents = append(view.Agents, agent.Name)
		if agent.Default {
			view.DefaultAgent = agent.Name
		}
	}
	return view, nil
}
