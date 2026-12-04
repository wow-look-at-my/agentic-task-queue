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
	Title    *string   `json:"title"`
	Body     *string   `json:"body"`
	Repo     *string   `json:"repo"`
	Base     *string   `json:"base"`
	Repos    *[]string `json:"repos"`
	Agent    *string   `json:"agent"`
	Priority *int      `json:"priority"`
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
	if in.Repos != nil {
		t.Repos = *in.Repos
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
	t.Repos = workspace(t.Repo, t.Repos)
}

// workspace removes blanks, repeats and the task repository from the extra repositories. The shim clones each name into its own directory, so a repeat fails the run.
func workspace(repo string, names []string) []string {
	var out []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || name == repo || slices.Contains(out, name) {
			continue
		}
		out = append(out, name)
	}
	return out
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
	for _, name := range t.Repos {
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
		bases, err := s.bases(r, task)
		if err != nil {
			return nil, err
		}
		for i, name := range task.Workspace() {
			if _, err := s.Git.EnsureBranch(r.Context(), name, task.Branch, bases[i], true); err != nil {
				return nil, err
			}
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

// bases returns the branch each repository of the workspace starts from. The base of the task applies to its first repository.
func (s *Server) bases(r *http.Request, task queue.Task) ([]string, error) {
	var out []string
	for i, name := range task.Workspace() {
		if i == 0 && task.Base != "" {
			out = append(out, task.Base)
			continue
		}
		repo, ok := s.Cfg.Repo(name)
		if !ok {
			return nil, fail(http.StatusConflict, fmt.Sprintf("the repository %q is not in the configuration", name))
		}
		base, err := s.Git.BaseBranch(r.Context(), repo)
		if err != nil {
			return nil, err
		}
		out = append(out, base)
	}
	return out, nil
}

// reviewView tells a person how to look at the work of a task in one repository.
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

func (s *Server) review(r *http.Request) (any, error) {
	id, err := taskID(r)
	if err != nil {
		return nil, err
	}
	task, ok := s.Store.Get(id)
	if !ok {
		return nil, queue.ErrNotFound
	}
	if task.Branch == "" {
		return nil, fail(http.StatusConflict, fmt.Sprintf("task %d has no branch yet; it has not run", id))
	}
	bases, err := s.bases(r, task)
	if err != nil {
		return nil, err
	}
	var views []reviewView
	for i, name := range task.Workspace() {
		// A repository that joined the workspace after the last run has no task branch yet.
		if _, ok, err := s.Git.Head(r.Context(), name, task.Branch); err != nil || !ok {
			continue
		}
		changes, err := s.Git.Review(r.Context(), name, bases[i], task.Branch)
		if err != nil {
			return nil, err
		}
		views = append(views, reviewView{
			Repo:    name,
			Branch:  task.Branch,
			Base:    bases[i],
			Changes: changes,
			Store:   s.Git.Path(name),
			Fetch:   fmt.Sprintf("git fetch http://%s/git/%s.git %s", r.Host, name, task.Branch),
		})
	}
	return views, nil
}
