// Package llmproxy is the only path from a sandbox to a model API.
//
// It puts the real credentials on each request, counts the requests and tokens of one task run, and writes the conversation to the transcript.
package llmproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

const (
	maxRequestBody = 64 << 20
	maxEventText   = 32 << 10
	errorBodyHead  = 2 << 10
)

// Stats counts the model use of one task run.
type Stats struct {
	Requests     int
	InputTokens  int64
	OutputTokens int64
}

// Proxy forwards model requests for one task run.
type Proxy struct {
	providers []config.Provider
	limits    config.Limits
	emit      func(transcript.Event)
	client    *http.Client

	mu        sync.Mutex
	stats     Stats
	seen      map[[32]byte]bool
	exhausted chan struct{}
	spent     bool
}

// New makes the proxy for one task run. A nil client means the default transport with no timeout.
func New(providers []config.Provider, limits config.Limits, emit func(transcript.Event), client *http.Client) *Proxy {
	if client == nil {
		client = &http.Client{}
	}
	return &Proxy{
		providers: providers,
		limits:    limits,
		emit:      emit,
		client:    client,
		seen:      map[[32]byte]bool{},
		exhausted: make(chan struct{}),
	}
}

// Stats returns the counts so far.
func (p *Proxy) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// Exhausted is closed when the proxy first refuses a request for the budget.
func (p *Proxy) Exhausted() <-chan struct{} { return p.exhausted }

func (p *Proxy) note(kind, text, name string, data map[string]any) {
	p.emit(transcript.Event{Kind: kind, Text: transcript.Truncate(text, maxEventText), Name: name, Data: data})
}

// reserve counts one request against the budget. A non-empty result is the reason to refuse it.
func (p *Proxy) reserve() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	reason := ""
	switch {
	case p.limits.LLMRequests > 0 && p.stats.Requests >= p.limits.LLMRequests:
		reason = fmt.Sprintf("task budget exhausted: the limit is %d model requests", p.limits.LLMRequests)
	case p.limits.Tokens > 0 && p.stats.InputTokens+p.stats.OutputTokens >= p.limits.Tokens:
		reason = fmt.Sprintf("task budget exhausted: the limit is %d tokens", p.limits.Tokens)
	}
	if reason == "" {
		p.stats.Requests++
		return ""
	}
	if !p.spent {
		p.spent = true
		close(p.exhausted)
	}
	return reason
}

func fail(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": message, "type": kind}})
}

// dropped lists the request headers the proxy never forwards. The credential headers of the agent are placeholders.
var dropped = map[string]bool{
	"Authorization": true, "X-Api-Key": true, "Api-Key": true, "Accept-Encoding": true, "Content-Length": true,
}

var hopByHop = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func copyHeaders(dst, src http.Header, skip map[string]bool) {
	for name, values := range src {
		if skip[name] {
			continue
		}
		dst[name] = append([]string(nil), values...)
	}
	for _, name := range hopByHop {
		dst.Del(name)
	}
}

// ServeHTTP forwards /<provider>/<rest> to the upstream of that provider.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	var provider *config.Provider
	var known []string
	for i := range p.providers {
		known = append(known, p.providers[i].Name)
		if p.providers[i].Name == name {
			provider = &p.providers[i]
		}
	}
	if provider == nil {
		fail(w, http.StatusNotFound, "atq_proxy", fmt.Sprintf("unknown provider %q; configured: %s", name, strings.Join(known, ", ")))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(w, http.StatusRequestEntityTooLarge, "atq_proxy", "the request body is larger than the proxy accepts")
			return
		}
		fail(w, http.StatusBadRequest, "atq_proxy", "cannot read the request body: "+err.Error())
		return
	}
	if reason := p.reserve(); reason != "" {
		p.note(transcript.KindError, reason, "", nil)
		fail(w, http.StatusTooManyRequests, "atq_budget", reason)
		return
	}
	p.logRequest(body)

	target := provider.Upstream + "/" + rest
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
	if err != nil {
		fail(w, http.StatusBadRequest, "atq_proxy", err.Error())
		return
	}
	copyHeaders(out.Header, r.Header, dropped)
	for _, h := range provider.Headers {
		out.Header.Set(h.Name, h.Value)
	}
	started := time.Now()
	resp, err := p.client.Do(out)
	if err != nil {
		message := fmt.Sprintf("provider %s is not reachable: %v", provider.Name, err)
		p.note(transcript.KindError, message, "", nil)
		fail(w, http.StatusBadGateway, "atq_proxy", message)
		return
	}
	defer resp.Body.Close()

	copyHeaders(w.Header(), resp.Header, map[string]bool{"Content-Length": true})
	w.WriteHeader(resp.StatusCode)
	dec := newDecoder(resp.Header.Get("Content-Type"))
	relay(w, resp.Body, dec)
	p.finish(provider.Name, r.Method, "/"+rest, resp, dec, time.Since(started))
}

// relay sends the upstream body to the agent as it arrives, and feeds the same bytes to the decoder.
func relay(w http.ResponseWriter, body io.Reader, dec *decoder) {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			dec.write(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// finish writes the decoded answer and the usage line of one request.
func (p *Proxy) finish(provider, method, path string, resp *http.Response, dec *decoder, took time.Duration) {
	answer := dec.finish()
	if answer.thinking != "" {
		p.note(transcript.KindThinking, answer.thinking, "", nil)
	}
	if answer.text != "" {
		p.note(transcript.KindAssistant, answer.text, "", nil)
	}
	for _, call := range answer.calls {
		p.note(transcript.KindToolCall, call.args.String(), call.name, map[string]any{"id": call.id})
	}
	p.mu.Lock()
	p.stats.InputTokens += answer.in
	p.stats.OutputTokens += answer.out
	p.mu.Unlock()
	if resp.StatusCode >= http.StatusBadRequest {
		p.note(transcript.KindError, fmt.Sprintf("%s answered %s: %s", provider, resp.Status, dec.head), "", nil)
	}
	p.note(transcript.KindUsage,
		fmt.Sprintf("%s %s %s %d in=%d out=%d %s", provider, method, path, resp.StatusCode, answer.in, answer.out, took.Round(100*time.Millisecond)),
		"",
		map[string]any{
			"provider": provider, "path": path, "status": resp.StatusCode,
			"input_tokens": answer.in, "output_tokens": answer.out, "duration_ms": took.Milliseconds(),
		})
}
