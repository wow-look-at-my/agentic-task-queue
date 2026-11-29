// Package runner takes tasks off the queue, one at a time, and gives each
// sandbox run.
package runner

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gitstore"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
	"github.com/wow-look-at-my/agentic-task-queue/internal/sandbox"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// Runner owns the loop of the daemon.
type Runner struct {
	Cfg   *config.Config
	Store *queue.Store
	Git   *gitstore.Store
	Box   sandbox.Box
	Logs  *transcript.Registry
	// RetryEvery is the wait before the next try, after a failure that is not the fault of a task.
	RetryEvery time.Duration
	// StopGrace is the time a sandbox gets to save its work after a stop request. After it the sandbox is killed.
	StopGrace time.Duration

	mu      sync.Mutex
	paused  bool
	running int
	cancel  func()
	blocked string
	wake    chan struct{}
}

// Status is the state of the loop.
type Status struct {
	Paused bool `json:"paused"`
	// Running is the id of the task that has a sandbox now, or zero.
	Running int `json:"running"`
	// Blocked says why the loop cannot start the next task. The loop tries again on a fixed interval.
	Blocked string `json:"blocked,omitempty"`
}

// Status returns the state of the loop.
func (r *Runner) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return Status{Paused: r.paused, Running: r.running, Blocked: r.blocked}
}

func (r *Runner) poke() {
	r.mu.Lock()
	wake := r.wake
	r.mu.Unlock()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Pause lets the current run finish, and starts no new one.
func (r *Runner) Pause() {
	r.mu.Lock()
	r.paused = true
	r.mu.Unlock()
}

// Resume lets the loop start tasks again.
func (r *Runner) Resume() {
	r.mu.Lock()
	r.paused = false
	r.mu.Unlock()
	r.poke()
}

// Cancel stops the run of a task. It reports whether that task was running.
func (r *Runner) Cancel(id int) bool {
	r.mu.Lock()
	cancel := r.cancel
	match := r.running == id && cancel != nil
	r.mu.Unlock()
	if match {
		cancel()
	}
	return match
}

func (r *Runner) setRunning(id int, cancel func()) {
	r.mu.Lock()
	r.running, r.cancel = id, cancel
	r.mu.Unlock()
}

func (r *Runner) setBlocked(reason string) {
	r.mu.Lock()
	r.blocked = reason
	r.mu.Unlock()
}

// recover cleans up after a daemon that died with a run in flight. The sandbox of that run is gone, so the task goes back into the queue.
func (r *Runner) recover(ctx context.Context) error {
	for _, t := range r.Store.List() {
		if t.Status != queue.StatusRunning {
			continue
		}
		_, err := r.Store.Update(t.ID, func(t *queue.Task) error {
			t.Status = queue.StatusQueued
			t.Note = "the daemon stopped during the last run of this task"
			return nil
		})
		if err != nil {
			return err
		}
	}
	return r.Box.Cleanup(ctx)
}

// Loop runs tasks until ctx ends.
func (r *Runner) Loop(ctx context.Context) {
	if r.RetryEvery <= 0 {
		r.RetryEvery = 30 * time.Second
	}
	if r.StopGrace <= 0 {
		r.StopGrace = 90 * time.Second
	}
	r.mu.Lock()
	r.wake = make(chan struct{}, 1)
	wake := r.wake
	r.mu.Unlock()
	changes, unsubscribe := r.Store.Subscribe()
	defer unsubscribe()

	recovered := false
	for ctx.Err() == nil {
		if !recovered {
			if err := r.recover(ctx); err != nil {
				r.block(ctx, fmt.Errorf("cannot clean up after the last daemon: %w", err))
				continue
			}
			recovered = true
		}
		task, ok := r.Store.Next()
		if !ok || r.Status().Paused {
			r.setBlocked("")
			select {
			case <-ctx.Done():
			case <-changes:
			case <-wake:
			}
			continue
		}
		if err := r.runTask(ctx, task); err != nil {
			r.block(ctx, fmt.Errorf("task %d cannot start: %w", task.ID, err))
			continue
		}
		r.setBlocked("")
	}
}

// block records why the loop is stuck, and waits one retry interval. The interval is fixed, and the loop never gives up.
func (r *Runner) block(ctx context.Context, err error) {
	slog.Error("the runner is blocked", "error", err, "retry_in", r.RetryEvery)
	r.setBlocked(err.Error())
	select {
	case <-ctx.Done():
	case <-time.After(r.RetryEvery):
	}
}
