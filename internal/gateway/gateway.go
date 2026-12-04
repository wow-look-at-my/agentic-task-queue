// Package gateway is everything a sandbox can reach. The daemon serves one gateway for each task run, over the tunnel.
package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/wow-look-at-my/agentic-task-queue/internal/egress"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// Spec tells the shim how to run one task. The shim reads it from /task.
type Spec struct {
	TaskID int    `json:"task_id"`
	Title  string `json:"title"`
	// Prompt is the text for the first iteration. Continue is the text for each later one.
	Prompt   string `json:"prompt"`
	Continue string `json:"continue"`
	Repo     string `json:"repo"`
	Branch   string `json:"branch"`
	Base     string `json:"base"`
	// Checkouts are the repositories of the workspace, Repo first. The shim clones each on Branch, with its submodules, into Workdir.
	Checkouts []Checkout `json:"checkouts"`
	// Rewrites lead each upstream URL and submodule URL to the gateway.
	Rewrites []Rewrite `json:"rewrites,omitempty"`
	Workdir  string    `json:"workdir"`
	// Run and ContinueRun are shell commands. An empty ContinueRun means Run again.
	Run         string            `json:"run"`
	ContinueRun string            `json:"continue_run,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Files       []File            `json:"files,omitempty"`
	Iterations  int               `json:"iterations"`
	// Proxy is true when some host is reachable, so the shim sets the proxy variables.
	Proxy bool `json:"proxy"`
}

// Checkout is one repository the shim clones.
type Checkout struct {
	Repo string `json:"repo"`
	// URL is the origin of the checkout. It is the upstream, so that relative submodule URLs resolve as they do outside.
	URL string `json:"url,omitempty"`
	// Depth limits the history of the clone. Zero means the whole history.
	Depth int `json:"depth,omitempty"`
}

// Rewrite says that git fetches and pushes URL at the gateway path of Repo.
type Rewrite struct {
	URL  string `json:"url"`
	Repo string `json:"repo"`
}

// File is a file the shim writes before the agent starts.
type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Outcome is the declaration of the agent.
type Outcome struct {
	// Status is "done" or "gave_up".
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

// Report is what the shim says when it ends.
type Report struct {
	ExitCode   int  `json:"exit_code"`
	Iterations int  `json:"iterations"`
	Salvaged   bool `json:"salvaged"`
	// Error is a failure of the shim itself, such as a clone that did not work.
	Error string `json:"error,omitempty"`
}

// Note is a life cycle line the shim adds to the transcript.
type Note struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Gateway serves one task run.
type Gateway struct {
	Spec Spec
	Log  *transcript.Log
	// Git serves /git/ and LLM serves /llm/. Each gets the path with that prefix removed.
	Git    http.Handler
	LLM    http.Handler
	Egress *egress.Proxy

	mu      sync.Mutex
	outcome *Outcome
	report  *Report
	stop    chan struct{}
	stopped bool
}

// stopChan returns the channel that closes when the daemon wants the run to end.
func (g *Gateway) stopChan() chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stop == nil {
		g.stop = make(chan struct{})
	}
	return g.stop
}

// Stop asks the shim to end the agent, save the work and exit.
func (g *Gateway) Stop() {
	ch := g.stopChan()
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.stopped {
		g.stopped = true
		close(ch)
	}
}

// Outcome returns the declaration of the agent, when it made one.
func (g *Gateway) Outcome() (Outcome, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.outcome == nil {
		return Outcome{}, false
	}
	return *g.outcome, true
}

// Report returns the last words of the shim, when it sent them.
func (g *Gateway) Report() (Report, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.report == nil {
		return Report{}, false
	}
	return *g.report, true
}

// Handler returns the HTTP handler of the gateway.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /task", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, g.Spec)
	})
	mux.HandleFunc("GET /outcome", func(w http.ResponseWriter, _ *http.Request) {
		outcome, ok := g.Outcome()
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, outcome)
	})
	// The shim waits on this request. The answer means that it must stop.
	mux.HandleFunc("GET /stop", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-g.stopChan():
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST /outcome", g.postOutcome)
	mux.HandleFunc("POST /report", g.postReport)
	mux.HandleFunc("POST /note", g.postNote)
	mux.Handle("/git/", http.StripPrefix("/git", g.Git))
	mux.Handle("/llm/", http.StripPrefix("/llm", g.LLM))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if egress.IsProxyRequest(r) {
			g.Egress.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// readJSON decodes a small request body. It answers the failure itself.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err == nil {
		err = json.Unmarshal(body, v)
	}
	if err != nil {
		http.Error(w, "the body must be a small JSON document: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func (g *Gateway) postOutcome(w http.ResponseWriter, r *http.Request) {
	var o Outcome
	if !readJSON(w, r, &o) {
		return
	}
	if o.Status != "done" && o.Status != "gave_up" {
		http.Error(w, fmt.Sprintf("status %q must be done or gave_up", o.Status), http.StatusBadRequest)
		return
	}
	o.Summary = strings.TrimSpace(o.Summary)
	g.mu.Lock()
	g.outcome = &o
	g.mu.Unlock()
	g.Log.Add(transcript.KindSystem, fmt.Sprintf("the agent declared %s: %s", o.Status, o.Summary))
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) postReport(w http.ResponseWriter, r *http.Request) {
	var rep Report
	if !readJSON(w, r, &rep) {
		return
	}
	g.mu.Lock()
	g.report = &rep
	g.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) postNote(w http.ResponseWriter, r *http.Request) {
	var n Note
	if !readJSON(w, r, &n) {
		return
	}
	if n.Kind != transcript.KindError {
		n.Kind = transcript.KindSystem
	}
	g.Log.Add(n.Kind, n.Text)
	w.WriteHeader(http.StatusNoContent)
}
