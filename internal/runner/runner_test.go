package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
)

func TestTaskIsDoneAndTheLoopGoesOn(t *testing.T) {
	hookOut := filepath.Join(t.TempDir(), "hook.txt")
	w := newWorld(t, agentScript(t, "happy.sh"), "", func(cfg *config.Config) {
		cfg.OnFinish = [][]string{{"sh", fixture(t, "hook.sh"), hookOut}, {"sh", "-c", "exit 3"}}
		cfg.Sources = []config.Source{{Name: "jira", OnFinish: [][]string{{"sh", fixture(t, "hook.sh"), hookOut}}}}
	})
	first := w.add(queue.Task{Title: "Fix the first bug", Body: "It crashes."})
	second := w.add(queue.Task{Title: "Fix the second bug", Source: "jira", ExternalID: "ABC-7"})
	w.start()

	done := w.ended(first.ID)
	require.Equal(t, queue.StatusDone, done.Status, w.transcript(first.ID))
	assert.Equal(t, "atq/1-fix-the-first-bug", done.Branch)
	assert.Equal(t, 1, done.Attempts)
	require.NotNil(t, done.Result)
	assert.Equal(t, queue.OutcomeDone, done.Result.Outcome)
	assert.Equal(t, "fixed the bug in fix.txt", done.Result.Summary)
	assert.Equal(t, 1, done.Result.Commits)
	assert.Equal(t, 1, done.Result.Iterations)
	assert.False(t, done.Result.Salvaged)
	assert.NotNil(t, done.Started)
	assert.NotNil(t, done.Finished)

	// The work is in the store repository, on the branch of the task and nowhere else.
	assert.Equal(t, done.Result.Head, git(t, w.git.Path("app"), "rev-parse", "refs/heads/atq/1-fix-the-first-bug"))
	assert.Equal(t, "fixed", git(t, w.git.Path("app"), "show", "atq/1-fix-the-first-bug:fix.txt"))
	assert.Equal(t, "fix the bug", git(t, w.git.Path("app"), "log", "-1", "--format=%s", "atq/1-fix-the-first-bug"))

	other := w.ended(second.ID)
	require.Equal(t, queue.StatusDone, other.Status, w.transcript(second.ID))
	assert.Equal(t, "atq/2-fix-the-second-bug", other.Branch)
	assert.Equal(t, 2, w.box.runs, "the loop took the next task")
	assert.Equal(t, Status{}, w.runner.Status())

	text := w.transcript(first.ID)
	assert.Contains(t, text, "system: attempt 1 starts: branch atq/1-fix-the-first-bug in app from main, agent sh, image none")
	assert.Contains(t, text, "agent: agent: iteration 1 in ")
	assert.Contains(t, text, "system: the agent declared done: fixed the bug in fix.txt")
	assert.Contains(t, text, "system: the run ended: done, 1 commits on atq/1-fix-the-first-bug")
	assert.Contains(t, text, `error: the on-finish command "sh -c exit 3" failed`)

	hooks, err := os.ReadFile(hookOut)
	require.NoError(t, err)
	assert.Equal(t, "1 done done atq/1-fix-the-first-bug 1   [app]\n"+
		"2 done done atq/2-fix-the-second-bug 1 jira ABC-7 [app]\n"+
		"2 done done atq/2-fix-the-second-bug 1 jira ABC-7 [app]\n", string(hooks),
		"the global command runs for each task, and the command of the source runs for its task")
}

func TestAgentGivesUp(t *testing.T) {
	w := newWorld(t, agentScript(t, "giveup.sh"), "", nil)
	task := w.add(queue.Task{Title: "Impossible"})
	w.start()
	got := w.ended(task.ID)
	assert.Equal(t, queue.StatusGaveUp, got.Status)
	assert.Equal(t, queue.OutcomeGaveUp, got.Result.Outcome)
	assert.Equal(t, "the task is too hard", got.Result.Summary)
	assert.Zero(t, got.Result.Commits)
}

// Some agents run each tool with an empty environment. The commit, the push and the declaration must still work.
func TestAgentWithAnEmptyToolEnvironment(t *testing.T) {
	w := newWorld(t, agentScript(t, "clean-env.sh"), "", nil)
	task := w.add(queue.Task{Title: "Fix the bug"})
	w.start()
	got := w.ended(task.ID)
	require.Equal(t, queue.StatusDone, got.Status, w.transcript(task.ID))
	assert.Equal(t, "fixed with an empty environment", got.Result.Summary)
	assert.Equal(t, 1, got.Result.Commits)
	text := w.transcript(task.ID)
	assert.Contains(t, text, "agent: PUSH-URL: http://127.0.0.1:", "the checkout leads its origin to the gateway with no global git config")
	assert.NotContains(t, text, "the shim pushed commits", "the push of the agent reached the store")
	assert.Empty(t, git(t, w.cfg.Repos[0].Upstream, "branch", "--list", "atq/*"), "the upstream gets no push")
	assert.Equal(t, "atq agent <atq-agent@localhost>", git(t, w.git.Path("app"), "log", "-1", "--format=%an <%ae>", got.Branch))
}

func TestContinueUntilTheAgentDeclares(t *testing.T) {
	w := newWorld(t, agentScript(t, "idle.sh"), agentScript(t, "happy.sh"), nil)
	task := w.add(queue.Task{Title: "Needs a push"})
	w.start()
	got := w.ended(task.ID)
	require.Equal(t, queue.StatusDone, got.Status, w.transcript(task.ID))
	assert.Equal(t, 2, got.Result.Iterations)
	text := w.transcript(task.ID)
	assert.Contains(t, text, "agent: agent: I stop here")
	assert.Contains(t, text, "system: iteration 2: the agent starts")
	assert.Contains(t, text, "agent: agent: iteration 2 in ")
}

func TestNoDeclarationAndSalvage(t *testing.T) {
	w := newWorld(t, agentScript(t, "wip.sh"), "", nil)
	task := w.add(queue.Task{Title: "Half done"})
	w.start()
	got := w.ended(task.ID)
	assert.Equal(t, queue.StatusFailed, got.Status)
	assert.Equal(t, queue.OutcomeNoOutcome, got.Result.Outcome)
	assert.Equal(t, 3, got.Result.Iterations, "the shim runs the agent up to the limit")
	assert.Contains(t, got.Result.Detail, "declared nothing")
	assert.True(t, got.Result.Salvaged)
	assert.Equal(t, 1, got.Result.Commits, "the work the agent left is on the branch")
	assert.Equal(t, "half done", git(t, w.git.Path("app"), "show", got.Branch+":wip.txt"))
	assert.Equal(t, "WIP: work the agent left uncommitted", git(t, w.git.Path("app"), "log", "-1", "--format=%s", got.Branch))
}

func TestTimeoutSavesTheWork(t *testing.T) {
	w := newWorld(t, agentScript(t, "sleep.sh"), "", func(cfg *config.Config) {
		cfg.Limits.Wall = 5 * time.Second
	})
	task := w.add(queue.Task{Title: "Never ends"})
	w.start()
	got := w.ended(task.ID)
	assert.Equal(t, queue.StatusFailed, got.Status)
	assert.Equal(t, queue.OutcomeTimeout, got.Result.Outcome)
	assert.Contains(t, got.Result.Detail, "time limit of 5s")
	assert.True(t, got.Result.Salvaged, w.transcript(task.ID))
	assert.Equal(t, "half done", git(t, w.git.Path("app"), "show", got.Branch+":wip.txt"))
	assert.Contains(t, w.transcript(task.ID), "system: the daemon stopped the agent")
}

func TestCancelARunningTask(t *testing.T) {
	w := newWorld(t, agentScript(t, "sleep.sh"), "", nil)
	task := w.add(queue.Task{Title: "Cancel me"})
	w.start()
	assert.False(t, w.runner.Cancel(task.ID+50), "a task that does not run cannot be cancelled here")
	w.wait(task.ID, func(queue.Task) bool {
		events, _ := w.logs.Read(task.ID, 0)
		for _, e := range events {
			if e.Text == "agent: sleeping" {
				return true
			}
		}
		return false
	})
	assert.Equal(t, task.ID, w.runner.Status().Running)
	require.True(t, w.runner.Cancel(task.ID))
	got := w.ended(task.ID)
	assert.Equal(t, queue.StatusCancelled, got.Status)
	assert.Equal(t, queue.OutcomeCancelled, got.Result.Outcome)
}

func TestModelCallsGoThroughTheProxy(t *testing.T) {
	w := newWorld(t, agentScript(t, "llm.sh"), "", nil)
	task := w.add(queue.Task{Title: "Ask the model"})
	w.start()
	got := w.ended(task.ID)
	require.Equal(t, queue.StatusDone, got.Status, w.transcript(task.ID))
	assert.Equal(t, 1, got.Result.LLMRequests)
	assert.EqualValues(t, 40, got.Result.InputTokens)
	assert.EqualValues(t, 10, got.Result.OutputTokens)
	assert.Equal(t, 1, w.llmHits())
	text := w.transcript(task.ID)
	assert.Contains(t, text, "user: what is the fix?")
	assert.Contains(t, text, "assistant: the fix is to add fix.txt")
	assert.Contains(t, text, "usage: fake POST /v1/chat/completions 200 in=40 out=10")
}

func TestBudgetStopsTheRun(t *testing.T) {
	w := newWorld(t, agentScript(t, "budget.sh"), "", func(cfg *config.Config) {
		cfg.Limits.LLMRequests = 2
	})
	task := w.add(queue.Task{Title: "Talks too much"})
	w.start()
	got := w.ended(task.ID)
	assert.Equal(t, queue.StatusFailed, got.Status)
	assert.Equal(t, queue.OutcomeBudget, got.Result.Outcome)
	assert.Equal(t, 2, got.Result.LLMRequests)
	assert.Equal(t, 2, w.llmHits(), "a request over the budget never reaches the model API")
	assert.Contains(t, w.transcript(task.ID), "error: task budget exhausted: the limit is 2 model requests")
}

func TestSandboxLimits(t *testing.T) {
	w := newWorld(t, agentScript(t, "happy.sh"), "", nil)
	first := w.add(queue.Task{Title: "Other task"})
	w.start()
	require.Equal(t, queue.StatusDone, w.ended(first.ID).Status)

	// The second task probes what it can reach. lib is in its workspace.
	w.cfg.Agents[0].Run = agentScript(t, "escape.sh")
	mainBefore := git(t, w.git.Path("app"), "rev-parse", "refs/heads/main")
	libBefore := git(t, w.cfg.Repos[1].Upstream, "rev-parse", "HEAD")
	probe := w.add(queue.Task{Title: "Probe", Repos: []string{"lib"}})
	got := w.ended(probe.ID)
	require.Equal(t, queue.StatusDone, got.Status, w.transcript(probe.ID))

	text := w.transcript(probe.ID)
	assert.Contains(t, text, "agent: PUSH-MAIN: refused")
	assert.Contains(t, text, "agent: PUSH-NEW: refused")
	assert.Contains(t, text, "agent: OTHER-BRANCH: hidden")
	assert.Contains(t, text, "agent: LIB: readable")
	assert.Contains(t, text, "agent: PUSH-LIB: refused")
	assert.Contains(t, text, "agent: PUSH-LIB-BRANCH: allowed", "each repository of the workspace takes a push to the task branch")
	assert.Contains(t, text, "agent: EGRESS: 403")
	assert.Contains(t, text, "agent: PROXY-VAR: unset", "with no allowed host the proxy variables are not set")
	assert.Contains(t, text, "error: egress to example.test:80 refused")
	assert.Equal(t, mainBefore, git(t, w.git.Path("app"), "rev-parse", "refs/heads/main"))
	assert.Equal(t, libBefore, git(t, w.git.Path("lib"), "rev-parse", "refs/heads/main"))
}

// addSubmodule records a gitlink at path in the upstream dir, with url in .gitmodules.
func addSubmodule(t *testing.T, dir, path, url, commit string) {
	t.Helper()
	gitmodules := filepath.Join(dir, ".gitmodules")
	old, _ := os.ReadFile(gitmodules)
	entry := "[submodule \"" + path + "\"]\n\tpath = " + path + "\n\turl = " + url + "\n"
	require.NoError(t, os.WriteFile(gitmodules, append(old, entry...), 0o644))
	git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+commit+","+path)
	git(t, dir, "add", ".gitmodules")
	git(t, dir, "commit", "--quiet", "-m", "add submodule "+path)
}

func TestWorkspaceOfReposWithSubmodules(t *testing.T) {
	var app, lib string
	w := newWorld(t, agentScript(t, "workspace.sh"), "", func(cfg *config.Config) {
		app, lib = cfg.Repos[0].Upstream, cfg.Repos[1].Upstream
		cfg.Repos[0].Depth = 1
	})
	// tool is no configured repository, so the store mirrors it. deep is a submodule of tool, with a URL relative to the URL of tool.
	deep, tool := newUpstream(t), newUpstream(t)
	addSubmodule(t, tool, "deep", "../"+filepath.Base(deep), git(t, deep, "rev-parse", "HEAD"))
	addSubmodule(t, app, "vendor/lib", "../"+filepath.Base(lib), git(t, lib, "rev-parse", "HEAD"))
	addSubmodule(t, app, "tools/tool", tool, git(t, tool, "rev-parse", "HEAD"))

	task := w.add(queue.Task{Title: "Change both", Repos: []string{"lib"}})
	w.start()
	got := w.ended(task.ID)
	text := w.transcript(task.ID)
	require.Equal(t, queue.StatusDone, got.Status, text)

	assert.Contains(t, text, "agent: SHALLOW: true", "depth makes the clone shallow")
	assert.Contains(t, text, "agent: VENDOR: hello", "a submodule that is a configured repository is checked out")
	assert.Contains(t, text, "agent: TOOL: hello", "a submodule that no repository names is mirrored and checked out")
	assert.Contains(t, text, "agent: DEEP: hello", "a submodule inside a submodule is checked out")
	assert.Contains(t, text, "agent: ORIGIN-IS-UPSTREAM: 1")
	assert.Contains(t, text, "agent: ORIGIN-LEADS-TO-GATEWAY: 1", "a rewrite rule leads the upstream URL to the gateway")
	assert.Contains(t, text, "agent: SUBMODULE-LEADS-TO-GATEWAY: 1", "a submodule carries the rewrite rules in its own config")
	assert.Contains(t, text, "agent: LIB-BRANCH: "+got.Branch)
	assert.Contains(t, text, "system: submodule "+tool+" is served from the store repository sub-")
	assert.Contains(t, text, "the shim committed work the agent left uncommitted in lib")

	require.Len(t, got.Result.Branches, 2)
	assert.Equal(t, queue.BranchResult{Repo: "app", Base: "main", Head: git(t, w.git.Path("app"), "rev-parse", got.Branch), Commits: 1}, got.Result.Branches[0])
	assert.Equal(t, queue.BranchResult{Repo: "lib", Base: "main", Head: git(t, w.git.Path("lib"), "rev-parse", got.Branch), Commits: 1}, got.Result.Branches[1])
	assert.Equal(t, 2, got.Result.Commits)
	assert.True(t, got.Result.Salvaged)
	assert.Equal(t, "lib work", git(t, w.git.Path("lib"), "show", got.Branch+":lib.txt"))
	assert.Equal(t, "app work", git(t, w.git.Path("app"), "show", got.Branch+":app.txt"))
}

func TestTaskThatCannotRunIsRejected(t *testing.T) {
	w := newWorld(t, agentScript(t, "happy.sh"), "", nil)
	cases := []struct {
		task queue.Task
		want string
	}{
		{queue.Task{Title: "a", Repo: "nope"}, `the repository "nope" is not in the configuration`},
		{queue.Task{Title: "b", Agent: "nope"}, `the agent "nope" is not in the configuration`},
		{queue.Task{Title: "c", Repos: []string{"nope"}}, `the repository "nope" is not in the configuration`},
		{queue.Task{Title: "d", Base: "no-such-branch"}, `no branch "no-such-branch"`},
	}
	var ids []int
	for _, c := range cases {
		ids = append(ids, w.add(c.task).ID)
	}
	good := w.add(queue.Task{Title: "good"})
	w.start()
	for i, c := range cases {
		got := w.ended(ids[i])
		assert.Equal(t, queue.StatusFailed, got.Status)
		assert.Equal(t, queue.OutcomeError, got.Result.Outcome)
		assert.Contains(t, got.Result.Detail, c.want)
		assert.Contains(t, w.transcript(ids[i]), "error: the task cannot run: ")
	}
	assert.Equal(t, queue.StatusDone, w.ended(good.ID).Status, "a rejected task does not stop the queue")
	assert.Equal(t, 1, w.box.runs)
}

func TestAgentCommandThatCannotStart(t *testing.T) {
	w := newWorld(t, "definitely-not-a-command-atq", "", nil)
	task := w.add(queue.Task{Title: "Broken image"})
	w.start()
	got := w.ended(task.ID)
	assert.Equal(t, queue.StatusFailed, got.Status)
	assert.Equal(t, queue.OutcomeError, got.Result.Outcome)
	assert.Contains(t, got.Result.Detail, "the agent command cannot start (exit code 127)")
	assert.Equal(t, 1, got.Result.Iterations, "the shim does not try a missing command again")
}

func TestBlockedThenRecovers(t *testing.T) {
	w := newWorld(t, agentScript(t, "happy.sh"), "", nil)
	w.box.setFail(errors.New("docker is not running"))
	task := w.add(queue.Task{Title: "Wait for docker"})
	w.start()

	waiting := w.wait(task.ID, func(t queue.Task) bool { return t.Status == queue.StatusQueued && t.Note != "" && t.Attempts >= 2 })
	assert.Contains(t, waiting.Note, "docker is not running")
	assert.Contains(t, w.runner.Status().Blocked, "docker is not running")
	assert.Contains(t, w.transcript(task.ID), "error: the sandbox did not run: docker is not running")

	w.box.setFail(nil)
	got := w.ended(task.ID)
	assert.Equal(t, queue.StatusDone, got.Status, "the loop tries again until the sandbox runs")
	assert.Empty(t, got.Note)
	require.Eventually(t, func() bool { return w.runner.Status().Blocked == "" }, 10*time.Second, 10*time.Millisecond)
}

func TestUpstreamFailureBlocksAndKeepsTheTask(t *testing.T) {
	w := newWorld(t, agentScript(t, "happy.sh"), "", nil)
	good := w.cfg.Repos[0].Upstream
	w.cfg.Repos[0].Upstream = filepath.Join(t.TempDir(), "missing")
	task := w.add(queue.Task{Title: "No upstream yet"})
	w.start()
	require.Eventually(t, func() bool { return w.runner.Status().Blocked != "" }, 30*time.Second, 10*time.Millisecond)
	assert.Contains(t, w.runner.Status().Blocked, "task 1 cannot start: repository app: fetch from")
	still, _ := w.store.Get(task.ID)
	assert.Equal(t, queue.StatusQueued, still.Status)
	assert.Zero(t, w.box.runs)

	w.cfg.Repos[0].Upstream = good
	assert.Equal(t, queue.StatusDone, w.ended(task.ID).Status)
}

func TestRecoveryPauseAndShutdown(t *testing.T) {
	w := newWorld(t, agentScript(t, "sleep.sh"), "", nil)
	stale := w.add(queue.Task{Title: "Was running"})
	_, err := w.store.Update(stale.ID, func(t *queue.Task) error { t.Status = queue.StatusRunning; return nil })
	require.NoError(t, err)

	w.runner.Pause()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		w.runner.Loop(ctx)
	}()
	requeued := w.wait(stale.ID, func(t queue.Task) bool { return t.Status == queue.StatusQueued })
	assert.Contains(t, requeued.Note, "the daemon stopped during the last run")
	assert.Equal(t, 1, w.box.cleanups, "the loop removes the sandboxes of the last daemon")
	assert.True(t, w.runner.Status().Paused)
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, w.box.runs, "a paused loop starts nothing")

	w.runner.Resume()
	w.wait(stale.ID, func(t queue.Task) bool { return t.Status == queue.StatusRunning })
	require.Eventually(t, func() bool {
		events, _ := w.logs.Read(stale.ID, 0)
		for _, e := range events {
			if e.Text == "agent: sleeping" {
				return true
			}
		}
		return false
	}, 60*time.Second, 20*time.Millisecond)

	// The daemon stops. The run ends, the work is saved, and the task waits for the next daemon.
	cancel()
	select {
	case <-stopped:
	case <-time.After(60 * time.Second):
		t.Fatal("the loop did not stop")
	}
	after, _ := w.store.Get(stale.ID)
	assert.Equal(t, queue.StatusQueued, after.Status)
	assert.Contains(t, after.Note, "the daemon stopped during the last run")
	assert.Equal(t, "half done", git(t, w.git.Path("app"), "show", after.Branch+":wip.txt"), "the work of the interrupted run is on the branch")
}
