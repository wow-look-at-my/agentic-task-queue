package cli

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
)

//go:embed testdata/e2e-config.xml
var e2eConfig string

// TestMain makes the test binary the shim when a sandbox starts it. The daemon under test copies this binary into each container.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "shim" {
		if err := Execute("test"); err != nil {
			fmt.Fprintln(os.Stderr, "shim:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	return ln.Addr().String()
}

func getJSON(t *testing.T, url string, out any) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(raw, out), string(raw))
	}
	return resp.StatusCode
}

// TestTaskRunsInARealContainer drives the whole product: the serve command, the HTTP interface, a docker container with no network, the tunnel and the git remote. This also covers the model proxy and the teardown.
func TestTaskRunsInARealContainer(t *testing.T) {
	state := t.TempDir()
	upstream := t.TempDir()
	gitIn(t, upstream, "init", "--quiet", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(upstream, "README.md"), []byte("hello\n"), 0o644))
	gitIn(t, upstream, "add", "-A")
	gitIn(t, upstream, "commit", "--quiet", "-m", "first commit")
	mainHead := gitIn(t, upstream, "rev-parse", "HEAD")

	var mu sync.Mutex
	var sawKey, sawBody string
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sawKey, sawBody = r.Header.Get("Authorization"), string(body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"add fix.txt"}}],"usage":{"prompt_tokens":9,"completion_tokens":3}}`)
	}))
	defer llm.Close()

	self, err := os.Executable()
	require.NoError(t, err)
	listen := freeAddr(t)
	t.Setenv("ATQ_E2E_KEY", "e2e-real-key")
	configFile := filepath.Join(t.TempDir(), "config.xml")
	document := strings.NewReplacer("@STATE@", state, "@LISTEN@", listen, "@SHIM@", self, "@LLM@", llm.URL, "@UPSTREAM@", upstream).Replace(e2eConfig)
	require.NoError(t, os.WriteFile(configFile, []byte(document), 0o644))

	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	rootCmd.SetArgs([]string{"serve", "--config", configFile})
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

	resp, err := http.Post(base+"/api/tasks", "application/json", strings.NewReader(`{"title":"Fix the bug","body":"Add fix.txt.","repo":"app"}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var task queue.Task
	require.Eventually(t, func() bool {
		return getJSON(t, base+"/api/tasks/1", &task) == http.StatusOK && task.Status.Terminal()
	}, 5*time.Minute, 200*time.Millisecond, "the task did not end")

	raw, err := http.Get(base + "/api/tasks/1/transcript?follow=1")
	require.NoError(t, err)
	transcriptBytes, _ := io.ReadAll(raw.Body)
	_ = raw.Body.Close()
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(transcriptBytes)), "\n") {
		var event struct{ Kind, Text string }
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		lines = append(lines, event.Kind+": "+event.Text)
	}
	text := strings.Join(lines, "\n")

	require.Equal(t, queue.StatusDone, task.Status, text)
	assert.Equal(t, "atq/1-fix-the-bug", task.Branch)
	assert.Equal(t, "added fix.txt", task.Result.Summary)
	assert.Equal(t, 1, task.Result.Commits)
	assert.Equal(t, 1, task.Result.LLMRequests)
	assert.EqualValues(t, 9, task.Result.InputTokens)

	// The sandbox had the loopback interface and nothing else.
	assert.Contains(t, text, "agent: INTERFACES: lo \n")
	assert.Contains(t, text, "agent: NETWORK: none")
	// The API of the daemon and the model API answer on the host. The sandbox reaches neither directly.
	assert.Contains(t, text, "agent: DAEMON-API: none")
	assert.Contains(t, text, "agent: MODEL-DIRECT: none")
	// The credential stayed on the host. The model API still got it.
	assert.Contains(t, text, "agent: KEY-IN-SANDBOX: 0")
	mu.Lock()
	assert.Equal(t, "Bearer e2e-real-key", sawKey)
	assert.Contains(t, sawBody, "what is the fix?")
	mu.Unlock()
	assert.NotContains(t, text, "e2e-real-key")
	// The conversation is in the transcript, whatever program the agent is.
	assert.Contains(t, text, "user: what is the fix?")
	assert.Contains(t, text, "assistant: add fix.txt")
	assert.Contains(t, text, "agent: MODEL: {")
	// One branch accepts a push, and only that one.
	assert.Contains(t, text, "agent: PUSH-MAIN: refused")
	store := filepath.Join(state, "git", "app.git")
	assert.Equal(t, mainHead, gitIn(t, store, "rev-parse", "refs/heads/main"))
	assert.Equal(t, "fixed by the agent", gitIn(t, store, "show", "atq/1-fix-the-bug:fix.txt"))
	assert.Equal(t, task.Result.Head, gitIn(t, store, "rev-parse", "refs/heads/atq/1-fix-the-bug"))

	// The container is gone. The branch and the transcript stay.
	left, err := exec.Command("docker", "ps", "--all", "--quiet", "--filter", "label=atq.state="+state).Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(left)), "no container of this daemon is left")
	_, err = os.Stat(filepath.Join(state, "tasks", "1", "transcript.jsonl"))
	require.NoError(t, err)

	clientDrivesTheDaemon(t, base)
}

// clientDrivesTheDaemon installs the atq command and runs each of its commands against a live daemon that has one ended task.
func clientDrivesTheDaemon(t *testing.T, base string) {
	needAPICLI(t)
	dir, bin := t.TempDir(), t.TempDir()
	require.NoError(t, installCLI(dir, bin, false, io.Discard))
	atq := func(args ...string) (string, error) {
		cmd := exec.Command(filepath.Join(bin, "atq"), append([]string{"--quiet"}, args...)...)
		cmd.Env = append(os.Environ(), "ATQ_URL="+base, "NO_PROXY=127.0.0.1,localhost")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := atq(args...)
		require.NoError(t, err, "atq %v: %s", args, out)
		return out
	}

	listing := must("list")
	assert.Contains(t, listing, "Fix the bug")
	assert.Contains(t, listing, "done, 1 commits")
	assert.Contains(t, must("status"), `"running": 0`)
	board := must("board", "--watch", "off")
	assert.Contains(t, board, "Fix the bug")
	assert.Contains(t, board, "done, 1 commits")
	assert.Contains(t, must("repos"), `"name": "app"`)
	assert.Contains(t, must("agents"), `"name": "script"`)
	assert.Contains(t, must("review", "1"), "fix the bug")
	logs := must("logs", "1")
	assert.Contains(t, logs, "assistant: add fix.txt")
	assert.Contains(t, logs, "agent: NETWORK: none")
	assert.Contains(t, must("follow", "1"), "the run ended: done")

	added := must("add", "Held from the client", "--repo", "app", "--hold", "--priority", "3", "--body", "Not for now.")
	assert.Contains(t, added, `"status": "held"`)
	assert.NotContains(t, added, `"repos"`)
	must("edit", "2", "--title", "Renamed by the client", "--priority", "4", "--with", "lib")
	shown := must("show", "2")
	assert.Regexp(t, `"repos": \[\s*"lib"\s*\]`, shown)
	assert.Contains(t, shown, "Renamed by the client")
	assert.Contains(t, shown, `"priority": 4`)
	assert.Contains(t, shown, "Not for now.", "a flag that is absent leaves its field as it is")
	must("top", "2")
	must("bottom", "2")
	held := must("list", "--status", "held")
	assert.Contains(t, held, "Renamed by the client")
	assert.Contains(t, held, "app + lib", "the list shows the whole workspace")
	assert.NotContains(t, must("list", "--status", "queued"), "Renamed by the client")

	assert.Contains(t, must("pause"), `"paused": true`)
	assert.Contains(t, must("release", "2"), `"status": "queued"`)
	assert.Contains(t, must("hold", "2"), `"status": "held"`)
	assert.Contains(t, must("resume"), `"paused": false`)
	assert.Contains(t, must("cancel", "2"), `"status": "cancelled"`)
	// The daemon is paused for the retry, so the task stays in the queue while the test looks at it.
	must("pause")
	assert.Contains(t, must("retry", "2", "--reset"), `"status": "queued"`)
	assert.Contains(t, must("cancel", "2"), `"status": "cancelled"`)
	must("resume")
	assert.Contains(t, must("rm", "2", "--yes"), `"deleted": 2`)

	out, err := atq("show", "99")
	require.Error(t, err)
	assert.Contains(t, out, "task not found")
}

func TestCheckConfig(t *testing.T) {
	t.Setenv("ATQ_E2E_KEY", "k")
	configFile := filepath.Join(t.TempDir(), "config.xml")
	document := strings.NewReplacer("@STATE@", "/srv/state", "@LISTEN@", "127.0.0.1:7070", "@SHIM@", "", "@LLM@", "https://llm.example.test", "@UPSTREAM@", "/src/app").Replace(e2eConfig)
	require.NoError(t, os.WriteFile(configFile, []byte(document), 0o644))

	var out strings.Builder
	rootCmd.SetOut(&out)
	defer rootCmd.SetOut(nil)
	rootCmd.SetArgs([]string{"check-config", "--config", configFile})
	require.NoError(t, rootCmd.ExecuteContext(context.Background()))
	assert.Contains(t, out.String(), "is valid: 2 repos, 1 agents, 1 providers, 0 sources, 0 hosts reachable from a sandbox; state in /srv/state")

	missing := filepath.Join(t.TempDir(), "missing.xml")
	for _, command := range []string{"check-config", "serve"} {
		rootCmd.SetArgs([]string{command, "--config", missing})
		require.ErrorContains(t, rootCmd.ExecuteContext(context.Background()), "cannot read the configuration")
	}
}

func TestDeclareOutsideASandbox(t *testing.T) {
	t.Setenv("ATQ_GATEWAY", "")
	rootCmd.SetArgs([]string{"shim", "declare", "done", "--not-a-flag", "text"})
	require.ErrorContains(t, rootCmd.ExecuteContext(context.Background()), "works only inside a task sandbox")
}
