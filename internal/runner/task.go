// task.go holds outcomeShutdown.

package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/egress"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gateway"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gitstore"
	"github.com/wow-look-at-my/agentic-task-queue/internal/llmproxy"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
	"github.com/wow-look-at-my/agentic-task-queue/internal/sandbox"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
	"github.com/wow-look-at-my/agentic-task-queue/internal/tunnel"
)

// outcomeShutdown marks a run the daemon ended because the daemon itself stops.
const outcomeShutdown = "shutdown"

// errSkip means that the task changed after the loop picked it.
var errSkip = errors.New("the task is no longer queued")

// reject ends a task that can never run as it is written. The reason goes to the task and to its transcript.
func (r *Runner) reject(task queue.Task, reason string) error {
	now := time.Now().UTC()
	_, err := r.Store.Update(task.ID, func(t *queue.Task) error {
		t.Status = queue.StatusFailed
		t.Finished = &now
		t.Result = &queue.Result{Outcome: queue.OutcomeError, Detail: reason}
		return nil
	})
	if err != nil {
		return err
	}
	log, err := r.Logs.Open(task.ID)
	if err != nil {
		return err
	}
	log.Add(transcript.KindError, "the task cannot run: "+reason)
	return r.Logs.Close(task.ID)
}

// runTask gives one task its run. It returns an error only when the cause is outside the task; the task then stays in the queue.
func (r *Runner) runTask(ctx context.Context, task queue.Task) error {
	repo, ok := r.Cfg.Repo(task.Repo)
	if !ok {
		return r.reject(task, fmt.Sprintf("the repository %q is not in the configuration", task.Repo))
	}
	agent, ok := r.Cfg.Agent(task.Agent)
	if !ok {
		return r.reject(task, fmt.Sprintf("the agent %q is not in the configuration", task.Agent))
	}
	repos := []config.Repo{repo}
	for _, name := range task.Repos {
		extra, ok := r.Cfg.Repo(name)
		if !ok {
			return r.reject(task, fmt.Sprintf("the repository %q is not in the configuration", name))
		}
		repos = append(repos, extra)
	}
	for _, rp := range repos {
		if err := r.Git.Sync(ctx, rp); err != nil {
			return err
		}
	}
	bases, err := r.bases(ctx, task, repos)
	if err != nil {
		return r.reject(task, err.Error())
	}
	base := bases[0]
	branch := task.Branch
	if branch == "" {
		branch = gitstore.BranchName(task.ID, task.Title)
	}
	roots := make([]gitstore.Root, len(repos))
	for i, rp := range repos {
		if _, err := r.Git.EnsureBranch(ctx, rp.Name, branch, bases[i], false); err != nil {
			return r.reject(task, err.Error())
		}
		roots[i] = gitstore.Root{Repo: rp, Rev: branch}
	}
	subs, err := r.Git.Submodules(ctx, r.Cfg.Repos, roots)
	if err != nil {
		return r.reject(task, err.Error())
	}
	log, err := r.Logs.Open(task.ID)
	if err != nil {
		return err
	}
	defer func() {
		if err := r.Logs.Close(task.ID); err != nil {
			slog.Error("cannot close the transcript", "task", task.ID, "error", err)
		}
	}()

	now := time.Now().UTC()
	task, err = r.Store.Update(task.ID, func(t *queue.Task) error {
		if t.Status != queue.StatusQueued {
			return errSkip
		}
		t.Status = queue.StatusRunning
		t.Started, t.Finished = &now, nil
		t.Attempts++
		t.Branch = branch
		t.Result = nil
		t.Note = ""
		return nil
	})
	if errors.Is(err, errSkip) || errors.Is(err, queue.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var where []string
	for i, rp := range repos {
		where = append(where, fmt.Sprintf("%s from %s", rp.Name, bases[i]))
	}
	log.Add(transcript.KindSystem, fmt.Sprintf("attempt %d starts: branch %s in %s, agent %s, image %s",
		task.Attempts, branch, strings.Join(where, ", "), agent.Name, agent.Image))
	for _, sub := range subs {
		log.Add(transcript.KindSystem, fmt.Sprintf("submodule %s is served from the store repository %s", sub.URL, sub.Repo))
	}

	result, infra := r.execute(ctx, task, agent, repos, subs, base, branch, log)
	r.setRunning(0, nil)
	return r.finish(ctx, task, bases, result, infra, log)
}

// bases returns the branch each repository of the workspace starts from. The base of the task applies to its first repository. Each other repository starts from its own base.
func (r *Runner) bases(ctx context.Context, task queue.Task, repos []config.Repo) ([]string, error) {
	out := make([]string, len(repos))
	for i, rp := range repos {
		if i == 0 && task.Base != "" {
			out[i] = task.Base
			continue
		}
		base, err := r.Git.BaseBranch(ctx, rp)
		if err != nil {
			return nil, err
		}
		out[i] = base
	}
	return out, nil
}

// stopper asks a run to end, one time, and keeps the reason.
type stopper struct {
	mu     sync.Mutex
	reason string
	gw     *gateway.Gateway
	kill   context.CancelFunc
	grace  time.Duration
}

// stop asks the shim to save the work and exit. The sandbox is killed when the grace time is over.
func (s *stopper) stop(reason string) {
	s.mu.Lock()
	first := s.reason == ""
	if first {
		s.reason = reason
	}
	s.mu.Unlock()
	if !first {
		return
	}
	s.gw.Stop()
	time.AfterFunc(s.grace, s.kill)
}

func (s *stopper) why() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// execute runs the sandbox of one task and reads how it ended. infra is set when the sandbox never ran.
func (r *Runner) execute(ctx context.Context, task queue.Task, agent config.Agent, repos []config.Repo, subs []gitstore.Submodule, base, branch string, log *transcript.Log) (result queue.Result, infra error) {
	limits := r.Cfg.Limits
	llm := llmproxy.New(r.Cfg.Providers, limits, func(e transcript.Event) {
		if _, err := log.Append(e); err != nil {
			slog.Error("transcript event lost", "task", task.ID, "error", err)
		}
	}, nil)
	var visible []string
	if strings.HasPrefix(base, config.BranchPrefix) {
		visible = append(visible, base)
	}
	workspace := task.Workspace()
	read := slices.Clone(workspace)
	for _, sub := range subs {
		if !slices.Contains(read, sub.Repo) {
			read = append(read, sub.Repo)
		}
	}
	gw := &gateway.Gateway{
		Spec: r.spec(task, agent, repos, subs, base, branch),
		Log:  log,
		Git: r.Git.Handler(gitstore.Access{
			Read:       read,
			PushRepos:  workspace,
			PushBranch: branch,
			Visible:    visible,
		}),
		LLM: llm,
		Egress: &egress.Proxy{Allow: r.Cfg.Egress, Note: func(host, port string, allowed bool) {
			if allowed {
				log.Add(transcript.KindSystem, fmt.Sprintf("egress to %s:%s", host, port))
				return
			}
			log.Add(transcript.KindError, fmt.Sprintf("egress to %s:%s refused: the host is not on the list", host, port))
		}},
	}
	ln := tunnel.NewListener()
	srv := &http.Server{Handler: gw.Handler()}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	defer ln.Close()

	boxCtx, kill := context.WithCancel(context.Background())
	defer kill()
	halt := &stopper{gw: gw, kill: kill, grace: r.StopGrace}
	r.setRunning(task.ID, func() { halt.stop(queue.OutcomeCancelled) })
	if limits.Wall > 0 {
		timer := time.AfterFunc(limits.Wall, func() { halt.stop(queue.OutcomeTimeout) })
		defer timer.Stop()
	}
	go func() {
		select {
		case <-llm.Exhausted():
			halt.stop(queue.OutcomeBudget)
		case <-ctx.Done():
			halt.stop(outcomeShutdown)
		case <-boxCtx.Done():
		}
	}()

	code, err := r.Box.Run(boxCtx,
		sandbox.Container{
			Name:     fmt.Sprintf("atq-task-%d-%d", task.ID, task.Attempts),
			Image:    agent.Image,
			Platform: agent.Platform,
			Args:     r.Cfg.Sandbox.DockerArgs,
		},
		func(fromBox io.ReadCloser, toBox io.WriteCloser) {
			tunnel.Serve(boxCtx, fromBox, toBox, func(_ string, conn net.Conn) { ln.Handle(conn) })
		},
		func(line string) { log.Add(transcript.KindAgent, transcript.Truncate(line, 32<<10)) },
	)
	report, reported := gw.Report()
	if err != nil && !reported {
		return queue.Result{}, err
	}

	stats := llm.Stats()
	result = queue.Result{
		ExitCode:     code,
		Iterations:   report.Iterations,
		Salvaged:     report.Salvaged,
		LLMRequests:  stats.Requests,
		InputTokens:  stats.InputTokens,
		OutputTokens: stats.OutputTokens,
	}
	declared, hasDeclared := gw.Outcome()
	result.Summary = declared.Summary
	reason := halt.why()
	switch {
	case reason == queue.OutcomeCancelled:
		result.Outcome = queue.OutcomeCancelled
	case hasDeclared && declared.Status == "done":
		result.Outcome = queue.OutcomeDone
	case hasDeclared:
		result.Outcome = queue.OutcomeGaveUp
	case reason == outcomeShutdown:
		result.Outcome = outcomeShutdown
	case reason == queue.OutcomeTimeout:
		result.Outcome = queue.OutcomeTimeout
		result.Detail = fmt.Sprintf("the run reached the time limit of %s", limits.Wall)
	case reason == queue.OutcomeBudget:
		result.Outcome = queue.OutcomeBudget
		result.Detail = "the run reached the limit of model requests or tokens"
	case err != nil:
		result.Outcome = queue.OutcomeError
		result.Detail = err.Error()
	case reported && report.Error != "":
		result.Outcome = queue.OutcomeError
		result.Detail = report.Error
	case !reported:
		result.Outcome = queue.OutcomeError
		result.Detail = fmt.Sprintf("the sandbox ended with exit code %d and sent no report", code)
	default:
		result.Outcome = queue.OutcomeNoOutcome
		result.Detail = fmt.Sprintf("the agent stopped %d times and declared nothing", report.Iterations)
	}
	return result, nil
}

// finish stores how the run ended, and runs the hooks.
func (r *Runner) finish(ctx context.Context, task queue.Task, bases []string, result queue.Result, infra error, log *transcript.Log) error {
	requeue := func(note string) error {
		_, err := r.Store.Update(task.ID, func(t *queue.Task) error {
			t.Status = queue.StatusQueued
			t.Note = note
			return nil
		})
		return err
	}
	if infra != nil {
		log.Add(transcript.KindError, "the sandbox did not run: "+infra.Error())
		if err := requeue(infra.Error()); err != nil {
			return err
		}
		return infra
	}
	if result.Outcome == outcomeShutdown {
		log.Add(transcript.KindSystem, "the daemon stops; the task goes back into the queue")
		return requeue("the daemon stopped during the last run of this task")
	}

	// The context of the daemon can be over here, and the result must still be stored.
	gitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	for i, name := range task.Workspace() {
		branch := queue.BranchResult{Repo: name, Base: bases[i]}
		if head, ok, err := r.Git.Head(gitCtx, name, task.Branch); err == nil && ok {
			branch.Head = head
		}
		if commits, err := r.Git.Ahead(gitCtx, name, bases[i], task.Branch); err == nil {
			branch.Commits = commits
		} else {
			log.Add(transcript.KindError, fmt.Sprintf("cannot count the commits of the branch in %s: %v", name, err))
		}
		result.Branches = append(result.Branches, branch)
		result.Commits += branch.Commits
	}
	result.Head = result.Branches[0].Head

	status := queue.StatusFailed
	switch result.Outcome {
	case queue.OutcomeDone:
		status = queue.StatusDone
	case queue.OutcomeGaveUp:
		status = queue.StatusGaveUp
	case queue.OutcomeCancelled:
		status = queue.StatusCancelled
	}
	now := time.Now().UTC()
	done, err := r.Store.Update(task.ID, func(t *queue.Task) error {
		t.Status = status
		t.Finished = &now
		t.Result = &result
		return nil
	})
	if err != nil {
		return err
	}
	var counts []string
	for _, b := range result.Branches {
		counts = append(counts, fmt.Sprintf("%d in %s", b.Commits, b.Repo))
	}
	log.Add(transcript.KindSystem, fmt.Sprintf("the run ended: %s, %d commits on %s (%s). %s", result.Outcome, result.Commits, task.Branch, strings.Join(counts, ", "), result.Detail))
	r.hooks(gitCtx, done, log)
	return nil
}
