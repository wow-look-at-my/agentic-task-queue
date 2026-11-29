// slh_test.go holds TestSLHProfileRunsATask.

package cli

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
)

//go:embed testdata/slh-tool-call.sse
var slhToolCall string

//go:embed testdata/slh-answer.sse
var slhAnswer string

//go:embed testdata/slh-models.json
var slhModels string

//go:embed testdata/slh-shim.sh
var slhShim string

// finishCommand finds the path of the task-done command in a prompt.
var finishCommand = regexp.MustCompile(`[A-Za-z0-9/_.-]+/bin/task-done`)

// slhImageVar names the image of images/agent-slh. The image holds a private package, so a machine without it cannot run this test.
const slhImageVar = "ATQ_TEST_SLH_IMAGE"

// exampleFor changes the example config of the repository into one a test can serve. Each old text must be in the example.
func exampleFor(t *testing.T, pairs ...string) string {
	t.Helper()
	data, err := os.ReadFile("../../config.example.xml")
	require.NoError(t, err)
	document := string(data)
	for i := 0; i < len(pairs); i += 2 {
		require.Contains(t, document, pairs[i], "the example config changed; update this test")
	}
	return strings.NewReplacer(pairs...).Replace(document)
}

// serveDocument starts the serve command on a config document and returns the base URL of its API.
func serveDocument(t *testing.T, listen, document string) string {
	t.Helper()
	configFile := filepath.Join(t.TempDir(), "config.xml")
	require.NoError(t, os.WriteFile(configFile, []byte(document), 0o644))
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	rootCmd.SetArgs([]string{"serve", "--config", configFile})
	// cobra keeps the context of an earlier run on a subcommand, and that context has ended.
	serveCmd.SetContext(ctx)
	go func() { served <- rootCmd.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-served:
			assert.NoError(t, err)
		case <-time.After(2 * time.Minute):
			t.Error("the daemon did not stop")
		}
	})
	base := "http://" + listen
	var status map[string]any
	require.Eventually(t, func() bool { return getJSON(t, base+"/api/status", &status) == http.StatusOK }, time.Minute, 50*time.Millisecond)
	return base
}

// transcriptText returns the transcript of an ended task, one event on each line.
func transcriptText(t *testing.T, base, id string) string {
	t.Helper()
	resp, err := http.Get(base + "/api/tasks/" + id + "/transcript?follow=1")
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var event struct {
			Kind, Text, Name string
			Data             json.RawMessage
		}
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		lines = append(lines, event.Kind+": "+event.Name+" "+event.Text+" "+string(event.Data))
	}
	return strings.Join(lines, "\n")
}

// TestSLHProfileRunsATask runs the agent profile of the example config in the image of images/agent-slh. A stand-in for the model API tells slh to use its shell tool.
func TestSLHProfileRunsATask(t *testing.T) {
	image := os.Getenv(slhImageVar)
	if image == "" {
		t.Skip(slhImageVar + " names no image. Build images/agent-slh, then set the variable to the image name.")
	}
	state := t.TempDir()
	upstream := t.TempDir()
	gitIn(t, upstream, "init", "--quiet", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(upstream, "README.md"), []byte("hello\n"), 0o644))
	gitIn(t, upstream, "add", "-A")
	gitIn(t, upstream, "commit", "--quiet", "-m", "first commit")

	var mu sync.Mutex
	var sawKey, sawPath string
	var bodies []string
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, slhModels)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sawKey, sawPath = r.Header.Get("Authorization"), r.URL.Path
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		// The second request of the agent carries the result of the tool call.
		if strings.Contains(string(body), "tool_call_id") {
			_, _ = io.WriteString(w, slhAnswer)
			return
		}
		// slh gives a tool an empty environment, so the model must use the path that the prompt names.
		_, _ = io.WriteString(w, strings.ReplaceAll(slhToolCall, "@FINISH@", finishCommand.FindString(string(body))))
	}))
	defer llm.Close()

	self, err := os.Executable()
	require.NoError(t, err)
	shim := filepath.Join(t.TempDir(), "shim")
	require.NoError(t, os.WriteFile(shim, []byte(slhShim), 0o755))
	listen := freeAddr(t)
	t.Setenv("DEEPSEEK_API_KEY", "sk-slh-test")
	base := serveDocument(t, listen, exampleFor(t,
		`<state dir="${env:HOME}/.local/state/agentic-task-queue"/>`, `<state dir="`+state+`"/>`,
		`<api listen="127.0.0.1:7070"/>`, `<api listen="`+listen+`"/>`,
		"\t<sandbox>\n", `<sandbox shim-binary="`+shim+`"><docker-arg>--volume=`+self+`:/atq-test:ro</docker-arg>`,
		`upstream="https://api.deepseek.com"`, `upstream="`+llm.URL+`"`,
		`upstream="https://github.com/wow-look-at-my/api-cli.git"`, `upstream="`+upstream+`"`,
		`image="atq-agent-slh:latest"`, `image="`+image+`"`,
	))

	resp, err := http.Post(base+"/api/tasks", "application/json", strings.NewReader(`{"title":"Fix the bug","body":"Add fix.txt."}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var task queue.Task
	require.Eventually(t, func() bool {
		return getJSON(t, base+"/api/tasks/1", &task) == http.StatusOK && task.Status.Terminal()
	}, 5*time.Minute, 200*time.Millisecond, "the task did not end")
	text := transcriptText(t, base, "1")

	require.Equal(t, queue.StatusDone, task.Status, text)
	assert.Equal(t, "added fix.txt", task.Result.Summary)
	assert.Equal(t, 1, task.Result.Commits)
	assert.Equal(t, 1, task.Result.Iterations, "slh declared the outcome in its first run")
	assert.Equal(t, "fixed", gitIn(t, filepath.Join(state, "git", "api-cli.git"), "show", task.Branch+":fix.txt"))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "/v1/chat/completions", sawPath)
	assert.Equal(t, "Bearer sk-slh-test", sawKey, "the daemon puts the real key on the request")
	require.NotEmpty(t, bodies)
	assert.Contains(t, bodies[0], "Fix the bug", "the task reaches the model as the prompt")
	assert.NotContains(t, text, "sk-slh-test")
	assert.Contains(t, text, "tool_call: bash")
	assert.Contains(t, text, "task-done")
	assert.Contains(t, text, "assistant:  The fix is pushed.")
}
