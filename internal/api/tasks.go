// tasks.go holds taskInput.

package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
)

// taskInput is the body of an add or an edit. A field that is absent stays as it is.
type taskInput struct {
	Title     *string   `json:"title"`
	Body      *string   `json:"body"`
	Repo      *string   `json:"repo"`
	Base      *string   `json:"base"`
	ReadRepos *[]string `json:"read_repos"`
	Agent     *string   `json:"agent"`
	Priority  *int      `json:"priority"`
	// Hold keeps the task in the queue, and the runner skips it.
	Hold *bool `json:"hold"`
}

// apply writes the given fields into a task.
func (in taskInput) apply(t *queue.Task) {
	if in.Title != nil {
		t.Title = strings.TrimSpace(*in.Title)
	}
	if in.Body != nil {
		t.Body = *in.Body
	}
	if in.Repo != nil {
		t.Repo = strings.TrimSpace(*in.Repo)
	}
	if in.Base != nil {
		t.Base = strings.TrimSpace(*in.Base)
	}
	if in.ReadRepos != nil {
		t.ReadRepos = *in.ReadRepos
	}
	if in.Agent != nil {
		t.Agent = strings.TrimSpace(*in.Agent)
	}
	if in.Priority != nil {
		t.Priority = *in.Priority
	}
	if in.Hold != nil {
		t.Status = queue.StatusQueued
		if *in.Hold {
			t.Status = queue.StatusHeld
		}
	}
}

// check refuses a task that names something the configuration does not have. The runner would reject it later, and the person who adds it must hear it now.
func (s *Server) check(t queue.Task) error {
	if t.Title == "" {
		return fail(http.StatusBadRequest, "a task needs a title")
	}
	if _, ok := s.Cfg.Repo(t.Repo); !ok {
		return fail(http.StatusBadRequest, fmt.Sprintf("the repository %q is not in the configuration", t.Repo))
	}
	if _, ok := s.Cfg.Agent(t.Agent); !ok {
		return fail(http.StatusBadRequest, fmt.Sprintf("the agent %q is not in the configuration", t.Agent))
	}
	for _, name := range t.ReadRepos {
		if _, ok := s.Cfg.Repo(name); !ok {
			return fail(http.StatusBadRequest, fmt.Sprintf("the repository %q is not in the configuration", name))
		}
	}
	return nil
}

func (s *Server) list(r *http.Request) (any, error) {
	tasks := s.Store.List()
	if filter := r.URL.Query().Get("status"); filter != "" {
		wanted := strings.Split(filter, ",")
		tasks = slices.DeleteFunc(tasks, func(t queue.Task) bool { return !slices.Contains(wanted, string(t.Status)) })
	}
	return tasks, nil
}

func (s *Server) add(r *http.Request) (any, error) {
	var in taskInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	var t queue.Task
	in.apply(&t)
	// With one repository in the configuration, a task does not have to name it.
	if t.Repo == "" && len(s.Cfg.Repos) == 1 {
		t.Repo = s.Cfg.Repos[0].Name
	}
	if err := s.check(t); err != nil {
		return nil, err
	}
	return s.Store.Add(t)
}

func (s *Server) get(r *http.Request) (any, error) {
	id, err := taskID(r)
	if err != nil {
		return nil, err
	}
	task, ok := s.Store.Get(id)
	if !ok {
		return nil, queue.ErrNotFound
	}
	return task, nil
}

func waiting(t queue.Task) bool {
	return t.Status == queue.StatusQueued || t.Status == queue.StatusHeld
}

func (s *Server) edit(r *http.Request) (any, error) {
	id, err := taskID(r)
	if err != nil {
		return nil, err
	}
	var in taskInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.Store.Update(id, func(t *queue.Task) error {
		if !waiting(*t) {
			return fail(http.StatusConflict, fmt.Sprintf("task %d is %s; only a queued or held task can change", id, t.Status))
		}
		in.apply(t)
		return s.check(*t)
	})
}

func (s *Server) remove(r *http.Request) (any, error) {
	id, err := taskID(r)
	if err != nil {
		return nil, err
	}
	if err := s.Store.Delete(id); err != nil {
		return nil, err
	}
	return map[string]int{"deleted": id}, nil
}

func (s *Server) cancel(r *http.Request) (any, error) {
	id, err := taskID(r)
	if err != nil {
		return nil, err
	}
	if s.Loop.Cancel(id) {
		task, _ := s.Store.Get(id)
		return task, nil
	}
	now := time.Now().UTC()
	return s.Store.Update(id, func(t *queue.Task) error {
		if !waiting(*t) {
			return fail(http.StatusConflict, fmt.Sprintf("task %d is %s; there is nothing to cancel", id, t.Status))
		}
		t.Status = queue.StatusCancelled
		t.Finished = &now
		t.Result = &queue.Result{Outcome: queue.OutcomeCancelled, Detail: "cancelled before it ran"}
		return nil
	})
}

// retryInput is the body of a retry.
type retryInput struct {
	// Reset moves the task branch back to its base, so the next run starts with no earlier work.
	Reset bool `json:"reset"`
}

func (s *Server) retry(r *http.Request) (any, error) {
	id, err := taskID(r)
	if err != nil {
		return nil, err
	}
	var in retryInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	task, ok := s.Store.Get(id)
	if !ok {
		return nil, queue.ErrNotFound
	}
	if !task.Status.Terminal() {
		return nil, fail(http.StatusConflict, fmt.Sprintf("task %d is %s; only an ended task can run again", id, task.Status))
	}
	if in.Reset && task.Branch != "" {
		base, err := s.base(r, task)
		if err != nil {
			return nil, err
		}
		if _, err := s.Git.EnsureBranch(r.Context(), task.Repo, task.Branch, base, true); err != nil {
			return nil, err
		}
	}
	return s.Store.Update(id, func(t *queue.Task) error {
		if !t.Status.Terminal() {
			return fail(http.StatusConflict, fmt.Sprintf("task %d is %s; only an ended task can run again", id, t.Status))
		}
		t.Status = queue.StatusQueued
		t.Note = ""
		return nil
	})
}

func (s *Server) move(top bool) func(*http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		id, err := taskID(r)
		if err != nil {
			return nil, err
		}
		var task queue.Task
		if top {
			task, err = s.Store.MoveTop(id)
		} else {
			task, err = s.Store.MoveBottom(id)
		}
		if err != nil && !errors.Is(err, queue.ErrNotFound) {
			return nil, fail(http.StatusConflict, err.Error())
		}
		return task, err
	}
}

// base returns the branch a task starts from.
func (s *Server) base(r *http.Request, task queue.Task) (string, error) {
	if task.Base != "" {
		return task.Base, nil
	}
	repo, ok := s.Cfg.Repo(task.Repo)
	if !ok {
		return "", fail(http.StatusConflict, fmt.Sprintf("the repository %q is not in the configuration", task.Repo))
	}
	return s.Git.BaseBranch(r.Context(), repo)
}

// reviewView tells a person how to look at the work of a task.
type reviewView struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Base   string `json:"base"`
	// Changes lists the commit subjects and the size of the change.
	Changes string `json:"changes"`
	// Store is the bare repository on the machine of the daemon. Fetch names the same repository over HTTP.
	Store string `json:"store"`
	Fetch string `json:"fetch"`
}

// branched returns a task that has a branch, and the base of that branch.
func (s *Server) branched(r *http.Request) (queue.Task, string, error) {
	id, err := taskID(r)
	if err != nil {
		return queue.Task{}, "", err
	}
	task, ok := s.Store.Get(id)
	if !ok {
		return queue.Task{}, "", queue.ErrNotFound
	}
	if task.Branch == "" {
		return queue.Task{}, "", fail(http.StatusConflict, fmt.Sprintf("task %d has no branch yet; it has not run", id))
	}
	base, err := s.base(r, task)
	return task, base, err
}

// diffView is the patch a task branch adds to its base.
type diffView struct {
	Base   string `json:"base"`
	Branch string `json:"branch"`
	Diff   string `json:"diff"`
}

func (s *Server) diff(r *http.Request) (any, error) {
	task, base, err := s.branched(r)
	if err != nil {
		return nil, err
	}
	patch, err := s.Git.Diff(r.Context(), task.Repo, base, task.Branch)
	if err != nil {
		return nil, err
	}
	return diffView{Base: base, Branch: task.Branch, Diff: patch}, nil
}

func (s *Server) review(r *http.Request) (any, error) {
	task, base, err := s.branched(r)
	if err != nil {
		return nil, err
	}
	changes, err := s.Git.Review(r.Context(), task.Repo, base, task.Branch)
	if err != nil {
		return nil, err
	}
	return reviewView{
		Repo:    task.Repo,
		Branch:  task.Branch,
		Base:    base,
		Changes: changes,
		Store:   s.Git.Path(task.Repo),
		Fetch:   fmt.Sprintf("git fetch http://%s/git/%s.git %s", r.Host, task.Repo, task.Branch),
	}, nil
}
