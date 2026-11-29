package runner

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gitstore"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
	"github.com/wow-look-at-my/agentic-task-queue/internal/sandbox"
	"github.com/wow-look-at-my/agentic-task-queue/internal/shim"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// TestMain lets the test binary stand in for the task-done and task-giveup commands of a sandbox.
func TestMain(m *testing.M) {
	if len(os.Args) >= 4 && os.Args[1] == "shim" && os.Args[2] == "declare" {
		err := shim.Declare(context.Background(), os.Getenv("ATQ_GATEWAY"), os.Args[3], strings.Join(os.Args[4:], " "))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// localBox runs the real shim in this process, with pipes in place of the container stdio.
type localBox struct {
	mu       sync.Mutex
	runs     int
	cleanups int
	// fail makes the next runs fail before the shim starts.
	fail error
	// workdir is removed after each run, because a real sandbox starts with a new file system.
	workdir string
}

type lineWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	emit func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		line, err := w.buf.ReadString('\n')
		if err != nil {
			w.buf.WriteString(line)
			return len(p), nil
		}
		if line = strings.TrimRight(line, "\r\n"); line != "" {
			w.emit(line)
		}
	}
}

func (b *localBox) Run(ctx context.Context, _ sandbox.Container, serve func(io.ReadCloser, io.WriteCloser), logs func(string)) (int, error) {
	b.mu.Lock()
	b.runs++
	fail := b.fail
	b.mu.Unlock()
	if fail != nil {
		return 0, fail
	}
	self, err := os.Executable()
	if err != nil {
		return 0, err
	}
	home, err := os.MkdirTemp("", "atq-shim-home-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(home)
	defer os.RemoveAll(b.workdir)
	upR, upW := io.Pipe()
	downR, downW := io.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		serve(upR, downW)
	}()
	err = shim.Run(ctx, shim.Options{
		In: downR, Out: upW, Log: &lineWriter{emit: logs},
		Listen: "127.0.0.1:0", Self: self, Home: home, Pause: 10 * time.Millisecond,
	})
	_ = upW.Close()
	_ = downR.Close()
	_ = upR.Close()
	_ = downW.Close()
	<-served
	if err != nil {
		logs("shim: " + err.Error())
		return 1, nil
	}
	return 0, nil
}

func (b *localBox) Cleanup(context.Context) error {
	b.mu.Lock()
	b.cleanups++
	b.mu.Unlock()
	return nil
}

func (b *localBox) setFail(err error) {
	b.mu.Lock()
	b.fail = err
	b.mu.Unlock()
}

func gitEnv() []string {
	return append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test",
	)
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// newUpstream makes a repository with one commit on main.
func newUpstream(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "--quiet", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644))
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "--quiet", "-m", "first commit")
	return dir
}

//go:embed testdata/llm-reply.json
var llmReply string

// fixture returns the absolute path of a file in testdata.
func fixture(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", name))
	require.NoError(t, err)
	return path
}

// agentScript returns the shell command that runs one of the scripts in testdata as the agent.
func agentScript(t *testing.T, name string) string {
	return "exec sh " + fixture(t, name)
}

// world is a runner with everything around it.
type world struct {
	t      *testing.T
	cfg    *config.Config
	store  *queue.Store
	git    *gitstore.Store
	logs   *transcript.Registry
	box    *localBox
	runner *Runner
	// llm counts the requests that reach the fake model API.
	llm    *httptest.Server
	llmHit int
	llmMu  sync.Mutex
}

// newWorld builds a runner whose agent is the given shell command.
func newWorld(t *testing.T, run, cont string, change func(*config.Config)) *world {
	t.Helper()
	// A real sandbox has no proxy variables. The machine that runs the tests can have them.
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(name, "")
	}
	state := t.TempDir()
	w := &world{t: t, box: &localBox{}}
	w.llm = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		w.llmMu.Lock()
		w.llmHit++
		w.llmMu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(rw, llmReply)
	}))
	t.Cleanup(w.llm.Close)
	w.cfg = &config.Config{
		StateDir:  state,
		Limits:    config.Limits{Wall: time.Minute, Iterations: 3},
		Providers: []config.Provider{{Name: "fake", Upstream: w.llm.URL, Headers: []config.Header{{Name: "Authorization", Value: "Bearer real"}}}},
		Repos: []config.Repo{
			{Name: "app", Upstream: newUpstream(t)},
			{Name: "lib", Upstream: newUpstream(t)},
		},
		Agents: []config.Agent{{
			Name: "sh", Image: "none", Default: true, Workdir: filepath.Join(t.TempDir(), "work"), Run: run, Continue: cont,
			Env: []config.Header{{Name: "ATQ_QUESTION", Value: fixture(t, "question.json")}},
		}},
	}
	w.box.workdir = w.cfg.Agents[0].Workdir
	if change != nil {
		change(w.cfg)
	}
	var err error
	w.store, err = queue.Open(filepath.Join(state, "queue.json"))
	require.NoError(t, err)
	w.git, err = gitstore.Open(filepath.Join(state, "git"))
	require.NoError(t, err)
	w.logs = transcript.NewRegistry(filepath.Join(state, "tasks"))
	w.runner = &Runner{
		Cfg: w.cfg, Store: w.store, Git: w.git, Box: w.box, Logs: w.logs,
		RetryEvery: 50 * time.Millisecond, StopGrace: 20 * time.Second,
	}
	return w
}

// start runs the loop until the test ends.
func (w *world) start() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.runner.Loop(ctx)
	}()
	w.t.Cleanup(func() {
		cancel()
		<-done
	})
}

func (w *world) add(task queue.Task) queue.Task {
	w.t.Helper()
	if task.Repo == "" {
		task.Repo = "app"
	}
	added, err := w.store.Add(task)
	require.NoError(w.t, err)
	return added
}

// wait blocks until a task matches, and returns it.
func (w *world) wait(id int, match func(queue.Task) bool) queue.Task {
	w.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if task, ok := w.store.Get(id); ok && match(task) {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	task, _ := w.store.Get(id)
	w.t.Fatalf("task %d did not reach the expected state; it is %s with result %+v, note %q\n%s", id, task.Status, task.Result, task.Note, w.transcript(id))
	return task
}

// ended waits until a task has ended and the runner has let go of it, hooks included.
func (w *world) ended(id int) queue.Task {
	w.t.Helper()
	task := w.wait(id, func(t queue.Task) bool { return t.Status.Terminal() })
	// The transcript closes as the last step of a run, and Follow returns then.
	require.NoError(w.t, w.logs.Follow(context.Background(), id, 0, func(transcript.Event) error { return nil }))
	return task
}

// transcript returns the transcript of a task as "kind: text" lines.
func (w *world) transcript(id int) string {
	events, err := w.logs.Read(id, 0)
	if err != nil {
		return "transcript: " + err.Error()
	}
	var out strings.Builder
	for _, e := range events {
		fmt.Fprintf(&out, "%s: %s\n", e.Kind, e.Text)
	}
	return out.String()
}

func (w *world) llmHits() int {
	w.llmMu.Lock()
	defer w.llmMu.Unlock()
	return w.llmHit
}
