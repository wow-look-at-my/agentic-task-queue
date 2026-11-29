package llmproxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// rig is a proxy in front of one fake upstream.
type rig struct {
	proxy *Proxy
	url   string
	mu    sync.Mutex
	evs   []transcript.Event
}

func (r *rig) events() []transcript.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]transcript.Event(nil), r.evs...)
}

// kinds returns the events of the given kinds as "kind: text" lines.
func (r *rig) kinds(kinds ...string) []string {
	var out []string
	for _, e := range r.events() {
		for _, k := range kinds {
			if e.Kind == k {
				line := e.Kind + ": " + e.Text
				if e.Name != "" {
					line = e.Kind + " " + e.Name + ": " + e.Text
				}
				out = append(out, line)
			}
		}
	}
	return out
}

func newRig(t *testing.T, limits config.Limits, upstream http.Handler) *rig {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	r := &rig{}
	providers := []config.Provider{
		{Name: "deepseek", Upstream: up.URL, Headers: []config.Header{{Name: "Authorization", Value: "Bearer real-key"}}},
		{Name: "down", Upstream: "http://127.0.0.1:1"},
	}
	r.proxy = New(providers, limits, func(e transcript.Event) {
		r.mu.Lock()
		r.evs = append(r.evs, e)
		r.mu.Unlock()
	}, nil)
	front := httptest.NewServer(r.proxy)
	t.Cleanup(front.Close)
	r.url = front.URL
	return r
}

func post(t *testing.T, url, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

func jsonReply(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
}

func TestCredentialsAreSwapped(t *testing.T) {
	var got *http.Request
	var gotBody string
	r := newRig(t, config.Limits{}, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got = req.Clone(req.Context())
		body, _ := io.ReadAll(req.Body)
		gotBody = string(body)
		w.Header().Set("X-Upstream", "yes")
		_, _ = io.WriteString(w, `{}`)
	}))
	status, _ := post(t, r.url+"/deepseek/v1/chat/completions?beta=1", `{"model":"m"}`, map[string]string{
		"Authorization": "Bearer placeholder",
		"X-Api-Key":     "placeholder",
		"Api-Key":       "placeholder",
		"X-Custom":      "kept",
	})
	assert.Equal(t, http.StatusOK, status)
	require.NotNil(t, got)
	assert.Equal(t, "/v1/chat/completions", got.URL.Path)
	assert.Equal(t, "beta=1", got.URL.RawQuery)
	assert.Equal(t, "Bearer real-key", got.Header.Get("Authorization"), "the upstream gets the real credential")
	assert.Empty(t, got.Header.Get("X-Api-Key"), "a credential header of the agent is not forwarded")
	assert.Empty(t, got.Header.Get("Api-Key"))
	assert.Equal(t, "kept", got.Header.Get("X-Custom"))
	assert.Equal(t, `{"model":"m"}`, gotBody)
	for _, e := range r.events() {
		assert.NotContains(t, e.Text, "real-key", "the credential never reaches the transcript")
	}
}

func TestOpenAIPlainResponse(t *testing.T) {
	r := newRig(t, config.Limits{}, jsonReply(`{
		"choices":[{"message":{"role":"assistant","reasoning_content":"think","content":"hello","tool_calls":[
			{"id":"c1","function":{"name":"shell","arguments":"{\"cmd\":\"ls\"}"}},
			{"id":"c2","function":{"name":"read","arguments":"{}"}}]}}],
		"usage":{"prompt_tokens":11,"completion_tokens":7}}`))
	request := `{"messages":[
		{"role":"system","content":"be brief"},
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"earlier answer"},
		{"role":"tool","tool_call_id":"c0","content":"tool output"},
		{"role":"user","content":[{"type":"text","text":"part one"},{"type":"image_url"}]}]}`
	status, _ := post(t, r.url+"/deepseek/v1/chat/completions", request, nil)
	assert.Equal(t, http.StatusOK, status)

	assert.Equal(t, []string{
		"prompt: be brief",
		"user: hi",
		"tool_result: tool output",
		"user: part one",
		"user: [image_url]",
		"thinking: think",
		"assistant: hello",
		`tool_call shell: {"cmd":"ls"}`,
		"tool_call read: {}",
	}, r.kinds(transcript.KindPrompt, transcript.KindUser, transcript.KindToolResult, transcript.KindThinking, transcript.KindAssistant, transcript.KindToolCall))
	assert.Equal(t, Stats{Requests: 1, InputTokens: 11, OutputTokens: 7}, r.proxy.Stats())

	evs := r.events()
	last := evs[len(evs)-1]
	assert.Equal(t, transcript.KindUsage, last.Kind)
	assert.Contains(t, last.Text, "deepseek POST /v1/chat/completions 200 in=11 out=7")
	assert.Equal(t, "deepseek", last.Data["provider"])
	assert.Equal(t, 200, last.Data["status"])
	assert.EqualValues(t, 11, last.Data["input_tokens"])

	// The agent sends its history again, with one new message.
	next := strings.Replace(request, `]}`, `,{"role":"user","content":"and now?"}]}`, 1)
	r.mu.Lock()
	r.evs = nil
	r.mu.Unlock()
	post(t, r.url+"/deepseek/v1/chat/completions", next, nil)
	assert.Equal(t, []string{"user: and now?"}, r.kinds(transcript.KindPrompt, transcript.KindUser, transcript.KindToolResult),
		"a message the proxy saw before is not written again")
	assert.Equal(t, 2, r.proxy.Stats().Requests)
}

func TestAnthropicPlainResponse(t *testing.T) {
	r := newRig(t, config.Limits{}, jsonReply(`{"role":"assistant","content":[
		{"type":"thinking","thinking":"hmm"},
		{"type":"text","text":"done"},
		{"type":"tool_use","id":"t1","name":"bash","input":{"command":"ls"}}],
		"usage":{"input_tokens":5,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":4}}`))
	request := `{"system":[{"type":"text","text":"you are an agent"}],"messages":[
		{"role":"user","content":[{"type":"text","text":"fix it"}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"t0","name":"bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t0","content":[{"type":"text","text":"ok"},{"type":"text","text":"done"}]}]}]}`
	post(t, r.url+"/deepseek/v1/messages", request, nil)
	post(t, r.url+"/deepseek/v1/messages", request, nil)

	assert.Equal(t, []string{
		"prompt: you are an agent",
		"user: fix it",
		"tool_result: ok\ndone",
		"thinking: hmm",
		"assistant: done",
		`tool_call bash: {"command":"ls"}`,
		"thinking: hmm",
		"assistant: done",
		`tool_call bash: {"command":"ls"}`,
	}, r.kinds(transcript.KindPrompt, transcript.KindUser, transcript.KindToolResult, transcript.KindThinking, transcript.KindAssistant, transcript.KindToolCall),
		"the request side is written once, and each answer is written")
	assert.Equal(t, Stats{Requests: 2, InputTokens: 20, OutputTokens: 8}, r.proxy.Stats())
	for _, e := range r.events() {
		if e.Kind == transcript.KindToolResult {
			assert.Equal(t, "t0", e.Data["tool_use_id"])
		}
	}
}

func TestStringSystemPrompt(t *testing.T) {
	r := newRig(t, config.Limits{}, jsonReply(`{}`))
	post(t, r.url+"/deepseek/v1/messages", `{"system":"plain system","messages":[{"role":"developer","content":"dev note"}]}`, nil)
	assert.Equal(t, []string{"prompt: plain system", "prompt: dev note"}, r.kinds(transcript.KindPrompt))
}

func TestUnknownShapesAreForwarded(t *testing.T) {
	r := newRig(t, config.Limits{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "plain text, not JSON")
	}))
	for _, body := range []string{`not json`, `{"input":"embedding"}`, `{"messages":["odd",{"role":"user","content":7}]}`} {
		status, out := post(t, r.url+"/deepseek/v1/other", body, nil)
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, "plain text, not JSON", out)
	}
	assert.Len(t, r.kinds(transcript.KindUsage), 3, "each forwarded request has one usage line")
	assert.Empty(t, r.kinds(transcript.KindAssistant, transcript.KindToolCall))
}

func TestBudgetOfRequests(t *testing.T) {
	calls := 0
	r := newRig(t, config.Limits{LLMRequests: 2}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{}`)
	}))
	for range 2 {
		status, _ := post(t, r.url+"/deepseek/v1/x", `{}`, nil)
		assert.Equal(t, http.StatusOK, status)
	}
	select {
	case <-r.proxy.Exhausted():
		t.Fatal("the budget is not spent yet")
	default:
	}
	for range 2 {
		status, body := post(t, r.url+"/deepseek/v1/x", `{}`, nil)
		assert.Equal(t, http.StatusTooManyRequests, status)
		var parsed struct {
			Error struct{ Message, Type string }
		}
		require.NoError(t, json.Unmarshal([]byte(body), &parsed))
		assert.Equal(t, "atq_budget", parsed.Error.Type)
		assert.Contains(t, parsed.Error.Message, "the limit is 2 model requests")
	}
	<-r.proxy.Exhausted()
	assert.Equal(t, 2, calls, "a refused request never reaches the upstream")
	assert.Len(t, r.kinds(transcript.KindError), 2)
}

func TestBudgetOfTokens(t *testing.T) {
	r := newRig(t, config.Limits{Tokens: 100}, jsonReply(`{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":90,"completion_tokens":20}}`))
	status, _ := post(t, r.url+"/deepseek/v1/x", `{}`, nil)
	assert.Equal(t, http.StatusOK, status)
	status, body := post(t, r.url+"/deepseek/v1/x", `{}`, nil)
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Contains(t, body, "the limit is 100 tokens")
	<-r.proxy.Exhausted()
}

func TestFailures(t *testing.T) {
	r := newRig(t, config.Limits{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"upstream exploded"}`)
	}))

	status, body := post(t, r.url+"/nope/v1/x", `{}`, nil)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Contains(t, body, `unknown provider \"nope\"; configured: deepseek, down`)

	status, body = post(t, r.url+"/down/v1/x", `{}`, nil)
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Contains(t, body, "provider down is not reachable")

	status, body = post(t, r.url+"/deepseek/v1/x", `{}`, nil)
	assert.Equal(t, http.StatusInternalServerError, status, "an upstream error status passes through")
	assert.Equal(t, `{"error":"upstream exploded"}`, body)

	errs := r.kinds(transcript.KindError)
	require.Len(t, errs, 2)
	assert.Contains(t, errs[0], "provider down is not reachable")
	assert.Contains(t, errs[1], "deepseek answered 500 Internal Server Error")
	assert.Contains(t, errs[1], "upstream exploded")

	status, _ = post(t, r.url+"/deepseek/v1/x", strings.Repeat("x", maxRequestBody+1), nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, status)
}

func TestBadRequestBodyAndTarget(t *testing.T) {
	r := newRig(t, config.Limits{}, jsonReply(`{}`))
	req := httptest.NewRequest(http.MethodPost, "/deepseek/v1/x", errReader{})
	rec := httptest.NewRecorder()
	r.proxy.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	req = httptest.NewRequest(http.MethodPost, "/deepseek/v1/x", strings.NewReader(`{}`))
	req.Method = "BAD METHOD"
	rec = httptest.NewRecorder()
	r.proxy.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestLongTextIsCut(t *testing.T) {
	long := strings.Repeat("a", maxEventText+500)
	reply, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": long}}}})
	require.NoError(t, err)
	r := newRig(t, config.Limits{}, jsonReply(string(reply)))
	_, body := post(t, r.url+"/deepseek/v1/x", `{}`, nil)
	assert.Equal(t, len(reply), len(body), "the agent gets the whole answer")
	got := r.kinds(transcript.KindAssistant)
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "[truncated 500 bytes]")
}

func TestConcurrentRequests(t *testing.T) {
	r := newRig(t, config.Limits{}, jsonReply(`{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(r.url+"/deepseek/v1/x", "application/json", bytes.NewReader([]byte(`{"messages":[{"role":"user","content":"same"}]}`)))
			if assert.NoError(t, err) {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, Stats{Requests: 20, InputTokens: 20, OutputTokens: 20}, r.proxy.Stats())
	assert.Len(t, r.kinds(transcript.KindUser), 1)
}
