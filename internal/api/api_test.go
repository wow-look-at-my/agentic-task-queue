package api

import (
	"bufio"
	"context"
	"encoding/json"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gitstore"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
	"github.com/wow-look-at-my/agentic-task-queue/internal/runner"
	"github.com/wow-look-at-my/agentic-task-queue/internal/source"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// fakeLoop stands in for the runner.
type fakeLoop struct {
	mu        sync.Mutex
	status    runner.Status
	cancelled []int
}

func (l *fakeLoop) Status() runner.Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status
}

func (l *fakeLoop) Pause()  { l.mu.Lock(); l.status.Paused = true; l.mu.Unlock() }
func (l *fakeLoop) Resume() { l.mu.Lock(); l.status.Paused = false; l.mu.Unlock() }

func (l *fakeLoop) Cancel(id int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.status.Running != id {
		return false
	}
	l.cancelled = append(l.cancelled, id)
	return true
}

type rig struct {
	t      *testing.T
	server *Server
	loop   *fakeLoop
	url    string
	token  string
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func newRig(t *testing.T, token string) *rig {
	t.Helper()
	state := t.TempDir()
	store, err := queue.Open(filepath.Join(state, "queue.json"))
	require.NoError(t, err)
	repos, err := gitstore.Open(filepath.Join(state, "git"))
	require.NoError(t, err)

	upstream := t.TempDir()
	git(t, upstream, "init", "--quiet", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(upstream, "README.md"), []byte("hello\n"), 0o644))
	git(t, upstream, "add", "-A")
	git(t, upstream, "commit", "--quiet", "-m", "first commit")

	cfg := &config.Config{
		API:    config.API{Listen: "127.0.0.1:7070", Token: token},
		Repos:  []config.Repo{{Name: "app", Upstream: upstream}, {Name: "lib", Upstream: upstream}},
		Agents: []config.Agent{{Name: "slh", Default: true}, {Name: "other"}},
	}
	for _, repo := range cfg.Repos {
		require.NoError(t, repos.Sync(context.Background(), repo))
	}
	loop := &fakeLoop{}
	poller := &source.Poller{Source: config.Source{Name: "jira", Interval: time.Minute}, Cfg: cfg, Store: store}
	server := &Server{Cfg: cfg, Store: store, Loop: loop, Logs: transcript.NewRegistry(filepath.Join(state, "tasks")), Git: repos, Sources: []*source.Poller{poller}}
	srv := httptest.NewServer(server.Handler())
	t.Cleanup(srv.Close)
	return &rig{t: t, server: server, loop: loop, url: srv.URL, token: token}
}

// call sends one request and decodes the JSON answer into out.
func (r *rig) call(method, path, body string, out any) int {
	r.t.Helper()
	req, err := http.NewRequest(method, r.url+path, strings.NewReader(body))
	require.NoError(r.t, err)
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(r.t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(r.t, err)
	if out != nil {
		require.NoError(r.t, json.Unmarshal(raw, out), "%s %s: %s", method, path, raw)
	}
	return resp.StatusCode
}

// refused sends a request that must fail, and returns the error text.
func (r *rig) refused(method, path, body string, want int) string {
	r.t.Helper()
	var answer struct{ Error string }
	assert.Equal(r.t, want, r.call(method, path, body, &answer), "%s %s", method, path)
	return answer.Error
}

func (r *rig) add(body string) queue.Task {
	r.t.Helper()
	var task queue.Task
	require.Equal(r.t, http.StatusOK, r.call(http.MethodPost, "/api/tasks", body, &task))
	return task
}

func (r *rig) setStatus(id int, status queue.Status) {
	r.t.Helper()
	_, err := r.server.Store.Update(id, func(t *queue.Task) error { t.Status = status; return nil })
	require.NoError(r.t, err)
}

func TestAddListGet(t *testing.T) {
	r := newRig(t, "")
	first := r.add(`{"title":" Fix it ","repo":"app","body":"details","priority":3,"repos":["lib"],"agent":"other","base":"main"}`)
	assert.Equal(t, "Fix it", first.Title)
	assert.Equal(t, queue.StatusQueued, first.Status)
	assert.Equal(t, []string{"lib"}, first.Repos)
	cleaned := r.add(`{"title":"Both","repo":"app","repos":[" lib ","app","","lib"]}`)
	assert.Equal(t, []string{"lib"}, cleaned.Repos, "a blank, a repeat and the task repository are dropped")
	held := r.add(`{"title":"Later","repo":"lib","hold":true}`)
	assert.Equal(t, queue.StatusHeld, held.Status)

	var tasks []queue.Task
	require.Equal(t, http.StatusOK, r.call(http.MethodGet, "/api/tasks", "", &tasks))
	assert.Len(t, tasks, 3)
	require.Equal(t, http.StatusOK, r.call(http.MethodGet, "/api/tasks?status=held,done", "", &tasks))
	require.Len(t, tasks, 1)
	assert.Equal(t, held.ID, tasks[0].ID)

	var got queue.Task
	require.Equal(t, http.StatusOK, r.call(http.MethodGet, "/api/tasks/1", "", &got))
	assert.Equal(t, "details", got.Body)
	assert.Contains(t, r.refused(http.MethodGet, "/api/tasks/99", "", http.StatusNotFound), "task not found")
	assert.Contains(t, r.refused(http.MethodGet, "/api/tasks/abc", "", http.StatusBadRequest), "must be a number")

	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks", `{"title":"x"}`, http.StatusBadRequest), `the repository "" is not in the configuration`)
	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks", `{"repo":"app"}`, http.StatusBadRequest), "needs a title")
	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks", `{"title":"x","repo":"app","agent":"nope"}`, http.StatusBadRequest), `the agent "nope"`)
	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks", `{"title":"x","repo":"app","repos":["nope"]}`, http.StatusBadRequest), `the repository "nope"`)
	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks", `{"title":"x","repo":"app","titel":"y"}`, http.StatusBadRequest), "unknown field")
	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks", `{not json`, http.StatusBadRequest), "not the expected JSON")
}

func TestSingleRepoIsTheDefault(t *testing.T) {
	r := newRig(t, "")
	r.server.Cfg.Repos = r.server.Cfg.Repos[:1]
	task := r.add(`{"title":"No repo named"}`)
	assert.Equal(t, "app", task.Repo)
}

func TestEditMoveDelete(t *testing.T) {
	r := newRig(t, "")
	a := r.add(`{"title":"a","repo":"app"}`)
	b := r.add(`{"title":"b","repo":"app"}`)

	var edited queue.Task
	require.Equal(t, http.StatusOK, r.call(http.MethodPatch, "/api/tasks/1", `{"title":"a2","priority":-1,"hold":true}`, &edited))
	assert.Equal(t, "a2", edited.Title)
	assert.Equal(t, -1, edited.Priority)
	assert.Equal(t, queue.StatusHeld, edited.Status)
	require.Equal(t, http.StatusOK, r.call(http.MethodPatch, "/api/tasks/1", `{"hold":false}`, &edited))
	assert.Equal(t, queue.StatusQueued, edited.Status)
	assert.Equal(t, "a2", edited.Title, "a field that is absent stays as it is")
	require.Equal(t, http.StatusOK, r.call(http.MethodPatch, "/api/tasks/1", `{"repos":["lib"]}`, &edited))
	assert.Equal(t, []string{"lib"}, edited.Repos)
	var narrowed queue.Task
	require.Equal(t, http.StatusOK, r.call(http.MethodPatch, "/api/tasks/1", `{"repo":"lib"}`, &narrowed))
	assert.Empty(t, narrowed.Repos, "the task repository leaves the extra repositories")
	require.Equal(t, http.StatusOK, r.call(http.MethodPatch, "/api/tasks/1", `{"repo":"app"}`, &edited))
	assert.Contains(t, r.refused(http.MethodPatch, "/api/tasks/1", `{"repo":"nope"}`, http.StatusBadRequest), `the repository "nope"`)
	assert.Contains(t, r.refused(http.MethodPatch, "/api/tasks/99", `{}`, http.StatusNotFound), "task not found")
	assert.Contains(t, r.refused(http.MethodPatch, "/api/tasks/x", `{}`, http.StatusBadRequest), "must be a number")
	assert.Contains(t, r.refused(http.MethodPatch, "/api/tasks/1", `[`, http.StatusBadRequest), "not the expected JSON")

	var moved queue.Task
	require.Equal(t, http.StatusOK, r.call(http.MethodPost, "/api/tasks/1/top", "", &moved))
	next, _ := r.server.Store.Next()
	assert.Equal(t, a.ID, next.ID)
	require.Equal(t, http.StatusOK, r.call(http.MethodPost, "/api/tasks/1/bottom", "", &moved))
	next, _ = r.server.Store.Next()
	assert.Equal(t, b.ID, next.ID)
	r.refused(http.MethodPost, "/api/tasks/99/top", "", http.StatusNotFound)
	r.refused(http.MethodPost, "/api/tasks/x/top", "", http.StatusBadRequest)

	r.setStatus(a.ID, queue.StatusRunning)
	assert.Contains(t, r.refused(http.MethodPatch, "/api/tasks/1", `{"title":"z"}`, http.StatusConflict), "only a queued or held task can change")
	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks/1/top", "", http.StatusConflict), "is running")
	assert.Contains(t, r.refused(http.MethodDelete, "/api/tasks/1", "", http.StatusConflict), "task is running")

	var deleted map[string]int
	require.Equal(t, http.StatusOK, r.call(http.MethodDelete, "/api/tasks/2", "", &deleted))
	assert.Equal(t, 2, deleted["deleted"])
	r.refused(http.MethodDelete, "/api/tasks/2", "", http.StatusNotFound)
	r.refused(http.MethodDelete, "/api/tasks/x", "", http.StatusBadRequest)
}

func TestCancelAndRetry(t *testing.T) {
	r := newRig(t, "")
	waiting := r.add(`{"title":"waiting","repo":"app"}`)
	running := r.add(`{"title":"running","repo":"app"}`)

	var got queue.Task
	require.Equal(t, http.StatusOK, r.call(http.MethodPost, "/api/tasks/1/cancel", "", &got))
	assert.Equal(t, queue.StatusCancelled, got.Status)
	assert.Equal(t, queue.OutcomeCancelled, got.Result.Outcome)
	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks/1/cancel", "", http.StatusConflict), "nothing to cancel")
	r.refused(http.MethodPost, "/api/tasks/99/cancel", "", http.StatusNotFound)
	r.refused(http.MethodPost, "/api/tasks/x/cancel", "", http.StatusBadRequest)

	r.setStatus(running.ID, queue.StatusRunning)
	r.loop.status.Running = running.ID
	require.Equal(t, http.StatusOK, r.call(http.MethodPost, "/api/tasks/2/cancel", "", &got))
	assert.Equal(t, []int{running.ID}, r.loop.cancelled, "a running task is cancelled through the runner")
	assert.Equal(t, queue.StatusRunning, got.Status, "the runner ends the run; the status changes when it has")

	assert.Contains(t, r.refused(http.MethodPost, "/api/tasks/2/retry", "", http.StatusConflict), "only an ended task can run again")
	require.Equal(t, http.StatusOK, r.call(http.MethodPost, "/api/tasks/1/retry", `{}`, &got))
	assert.Equal(t, queue.StatusQueued, got.Status)
	assert.Equal(t, waiting.ID, got.ID)
	r.refused(http.MethodPost, "/api/tasks/99/retry", "", http.StatusNotFound)
	r.refused(http.MethodPost, "/api/tasks/x/retry", "", http.StatusBadRequest)
	r.refused(http.MethodPost, "/api/tasks/1/retry", `{"fresh":true}`, http.StatusBadRequest)
}

// withBranch gives a task a branch in one repository that has one commit over main.
func (r *rig) withBranch(id int, repo, branch string) string {
	r.t.Helper()
	ctx := context.Background()
	_, err := r.server.Git.EnsureBranch(ctx, repo, branch, "main", false)
	require.NoError(r.t, err)
	work := r.t.TempDir()
	git(r.t, work, "clone", "--quiet", "--branch", branch, r.server.Git.Path(repo), ".")
	require.NoError(r.t, os.WriteFile(filepath.Join(work, "fix.txt"), []byte("fixed\n"), 0o644))
	git(r.t, work, "add", "-A")
	git(r.t, work, "commit", "--quiet", "-m", "fix the bug")
	git(r.t, work, "push", "--quiet", "origin", branch)
	_, err = r.server.Store.Update(id, func(t *queue.Task) error { t.Branch = branch; return nil })
	require.NoError(r.t, err)
	return git(r.t, work, "rev-parse", "HEAD")
}

func TestReviewRetryFromBaseAndGit(t *testing.T) {
	r := newRig(t, "")
	task := r.add(`{"title":"Fix the bug","repo":"app","repos":["lib"]}`)
	assert.Contains(t, r.refused(http.MethodGet, "/api/tasks/1/review", "", http.StatusConflict), "has no branch yet")
	r.refused(http.MethodGet, "/api/tasks/99/review", "", http.StatusNotFound)
	r.refused(http.MethodGet, "/api/tasks/x/review", "", http.StatusBadRequest)

	head := r.withBranch(task.ID, "app", "atq/1-fix-the-bug")
	var reviews []reviewView
	require.Equal(t, http.StatusOK, r.call(http.MethodGet, "/api/tasks/1/review", "", &reviews))
	require.Len(t, reviews, 1, "lib has no task branch yet, so it has nothing to review")
	review := reviews[0]
	assert.Equal(t, "app", review.Repo)
	assert.Equal(t, "main", review.Base)
	assert.Contains(t, review.Changes, "fix the bug")
	assert.Contains(t, review.Changes, "1 file changed")
	assert.Equal(t, r.server.Git.Path("app"), review.Store)
	assert.Equal(t, "git fetch "+r.url+"/git/app.git atq/1-fix-the-bug", review.Fetch)

	r.withBranch(task.ID, "lib", "atq/1-fix-the-bug")
	require.Equal(t, http.StatusOK, r.call(http.MethodGet, "/api/tasks/1/review", "", &reviews))
	require.Len(t, reviews, 2)
	assert.Equal(t, "lib", reviews[1].Repo)
	assert.Contains(t, reviews[1].Changes, "fix the bug")
	assert.Equal(t, "git fetch "+r.url+"/git/lib.git atq/1-fix-the-bug", reviews[1].Fetch)

	// The person who reviews fetches the branch of the task over HTTP.
	refs := git(t, "", "ls-remote", r.url+"/git/app.git")
	assert.Contains(t, refs, head+"\trefs/heads/atq/1-fix-the-bug")

	r.setStatus(task.ID, queue.StatusFailed)
	var got queue.Task
	require.Equal(t, http.StatusOK, r.call(http.MethodPost, "/api/tasks/1/retry", `{"reset":true}`, &got))
	assert.Equal(t, queue.StatusQueued, got.Status)
	reset, _, err := r.server.Git.Head(context.Background(), "app", "atq/1-fix-the-bug")
	require.NoError(t, err)
	main, _, err := r.server.Git.Head(context.Background(), "app", "main")
	require.NoError(t, err)
	assert.Equal(t, main, reset, "a retry from the base moves the branch back")
	libReset, _, err := r.server.Git.Head(context.Background(), "lib", "atq/1-fix-the-bug")
	require.NoError(t, err)
	assert.Equal(t, main, libReset, "the retry moves the branch back in each repository")

	// A task whose repository left the configuration cannot name its base.
	orphan := r.add(`{"title":"Orphan","repo":"lib"}`)
	_, err = r.server.Store.Update(orphan.ID, func(t *queue.Task) error { t.Branch = "atq/2-orphan"; t.Repo = "gone"; return nil })
	require.NoError(t, err)
	assert.Contains(t, r.refused(http.MethodGet, "/api/tasks/2/review", "", http.StatusConflict), `the repository "gone"`)
}

func TestStatusPauseResume(t *testing.T) {
	r := newRig(t, "")
	r.add(`{"title":"a","repo":"app"}`)
	r.add(`{"title":"b","repo":"app","hold":true}`)
	var status statusView
	require.Equal(t, http.StatusOK, r.call(http.MethodGet, "/api/status", "", &status))
	assert.Equal(t, map[string]int{"queued": 1, "held": 1}, status.Counts)
	assert.Equal(t, []string{"app", "lib"}, status.Repos)
	assert.Equal(t, []string{"slh", "other"}, status.Agents)
	assert.Equal(t, "slh", status.DefaultAgent)
	require.Len(t, status.Sources, 1)
	assert.Equal(t, "jira", status.Sources[0].Name)

	var loop runner.Status
	require.Equal(t, http.StatusOK, r.call(http.MethodPost, "/api/pause", "", &loop))
	assert.True(t, loop.Paused)
	require.Equal(t, http.StatusOK, r.call(http.MethodPost, "/api/resume", "", &loop))
	assert.False(t, loop.Paused)
}

func TestTranscript(t *testing.T) {
	r := newRig(t, "")
	task := r.add(`{"title":"a","repo":"app"}`)
	log, err := r.server.Logs.Open(task.ID)
	require.NoError(t, err)
	log.Add(transcript.KindSystem, "one")
	log.Add(transcript.KindAssistant, "two")

	resp, err := http.Get(r.url + "/api/tasks/1/transcript?after=1")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 1)
	var event transcript.Event
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &event))
	assert.Equal(t, "two", event.Text)

	// A follower gets the stored events, then each new event, and the stream ends with the run.
	resp, err = http.Get(r.url + "/api/tasks/1/transcript?follow=1")
	require.NoError(t, err)
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	read := func() string {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		var e transcript.Event
		require.NoError(t, json.Unmarshal([]byte(line), &e))
		return e.Text
	}
	assert.Equal(t, "one", read())
	assert.Equal(t, "two", read())
	log.Add(transcript.KindAgent, "three, live")
	assert.Equal(t, "three, live", read())
	require.NoError(t, r.server.Logs.Close(task.ID))
	_, err = reader.ReadString('\n')
	require.ErrorIs(t, err, io.EOF)

	r.refused(http.MethodGet, "/api/tasks/99/transcript", "", http.StatusNotFound)
	r.refused(http.MethodGet, "/api/tasks/x/transcript", "", http.StatusBadRequest)
	assert.Contains(t, r.refused(http.MethodGet, "/api/tasks/1/transcript?after=x", "", http.StatusBadRequest), "after must be a number")
}

func TestTokenGuardsTheAPIAndGit(t *testing.T) {
	r := newRig(t, "s3cret")
	r.add(`{"title":"a","repo":"app"}`)

	for _, path := range []string{"/api/tasks", "/api/status", "/git/app.git/info/refs?service=git-upload-pack"} {
		resp, err := http.Get(r.url + path)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, path)
	}
	req, _ := http.NewRequest(http.MethodGet, r.url+"/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// A git client sends the token as a password.
	withPassword := strings.Replace(r.url, "http://", "http://git:s3cret@", 1)
	assert.Contains(t, git(t, "", "ls-remote", withPassword+"/git/app.git"), "refs/heads/main")

	// The page itself holds no data, so it needs no token.
	resp, err = http.Get(r.url + "/")
	require.NoError(t, err)
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(page), "<title>agentic-task-queue</title>")
	for _, asset := range []string{"/app.js", "/dom.js", "/transcript.js", "/app.css"} {
		resp, err = http.Get(r.url + asset)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode, asset)
	}
}
