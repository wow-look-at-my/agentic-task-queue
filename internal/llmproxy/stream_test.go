package llmproxy

import (
	"bufio"
	_ "embed"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

//go:embed testdata/openai-stream.sse
var openAIStream string

//go:embed testdata/anthropic-stream.sse
var anthropicStream string

// streamReply sends a body in small pieces, so a line breaks across writes.
func streamReply(body string, piece int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for len(body) > 0 {
			n := min(piece, len(body))
			_, _ = io.WriteString(w, body[:n])
			w.(http.Flusher).Flush()
			body = body[n:]
		}
	})
}

var conversation = []string{transcript.KindThinking, transcript.KindAssistant, transcript.KindToolCall}

func TestOpenAIStream(t *testing.T) {
	for _, piece := range []int{7, 64, 1 << 20} {
		r := newRig(t, config.Limits{}, streamReply(openAIStream, piece))
		status, body := post(t, r.url+"/deepseek/v1/chat/completions", `{"stream":true}`, nil)
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, openAIStream, body, "the agent gets the stream unchanged")
		assert.Equal(t, []string{
			"thinking: let me think",
			"assistant: I will run it",
			`tool_call shell: {"cmd":"ls"}`,
			"tool_call read: {}",
		}, r.kinds(conversation...))
		assert.Equal(t, Stats{Requests: 1, InputTokens: 30, OutputTokens: 12}, r.proxy.Stats())
	}
}

func TestAnthropicStream(t *testing.T) {
	// The last line of this stream has no newline after it.
	trimmed := strings.TrimRight(anthropicStream, "\n")
	windows := strings.ReplaceAll(anthropicStream, "\n", "\r\n")
	for _, stream := range []string{anthropicStream, trimmed, windows} {
		r := newRig(t, config.Limits{}, streamReply(stream, 11))
		_, body := post(t, r.url+"/deepseek/v1/messages", `{"stream":true}`, nil)
		assert.Equal(t, stream, body)
		assert.Equal(t, []string{
			"thinking: plan",
			"assistant: working",
			`tool_call bash: {"command":"ls"}`,
		}, r.kinds(conversation...))
		assert.Equal(t, Stats{Requests: 1, InputTokens: 15, OutputTokens: 9}, r.proxy.Stats())
		for _, e := range r.events() {
			if e.Kind == transcript.KindToolCall {
				assert.Equal(t, "toolu_1", e.Data["id"])
			}
		}
	}
}

func TestStreamArrivesLive(t *testing.T) {
	release := make(chan struct{})
	r := newRig(t, config.Limits{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"one\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\" two\"}}]}\n\n")
	}))
	resp, err := http.Post(r.url+"/deepseek/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	defer resp.Body.Close()

	first := make(chan string, 1)
	reader := bufio.NewReader(resp.Body)
	go func() {
		line, _ := reader.ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		assert.Contains(t, line, `"one"`, "the first event arrives while the upstream still holds the second")
	case <-time.After(10 * time.Second):
		t.Fatal("the proxy held the stream back")
	}
	close(release)
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Contains(t, string(rest), `" two"`)
	assert.Equal(t, []string{"assistant: one two"}, r.kinds(conversation...))
}

func TestAgentLeavesMidStream(t *testing.T) {
	release := make(chan struct{})
	done := make(chan struct{})
	r := newRig(t, config.Limits{}, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer close(done)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-req.Context().Done():
		}
	}))
	resp, err := http.Post(r.url+"/deepseek/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	buf := make([]byte, 16)
	_, err = resp.Body.Read(buf)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	close(release)
	<-done
	require.Eventually(t, func() bool { return len(r.kinds(transcript.KindUsage)) == 1 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"assistant: partial"}, r.kinds(conversation...), "the text the model sent before the agent left is kept")
}
