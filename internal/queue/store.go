// store.go holds ErrNotFound.

package queue

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wow-look-at-my/go-containers/set"
)

// ErrNotFound means that no task has the id.
var ErrNotFound = errors.New("task not found")

// ErrRunning means that the change is not possible while the task runs.
var ErrRunning = errors.New("task is running")

// Store keeps the tasks in one JSON file.
type Store struct {
	mu   sync.Mutex
	path string
	data fileData
	subs set.Set[chan struct{}]
}

type fileData struct {
	NextID  int    `json:"next_id"`
	NextSeq int64  `json:"next_seq"`
	Tasks   []Task `json:"tasks"`
}

// Open loads the store file. A missing file gives an empty store. A file that does not parse is an error.
func Open(path string) (*Store, error) {
	s := &Store{path: path, data: fileData{NextID: 1, NextSeq: 1}, subs: set.New[chan struct{}]()}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	if err := json.Unmarshal(raw, &s.data); err != nil {
		return nil, fmt.Errorf("queue: %s does not parse, and the daemon does not replace it: %w", path, err)
	}
	return s, nil
}

// save writes a state to disk. The rename makes the change atomic.
func (s *Store) save(data fileData) error {
	raw, err := json.MarshalIndent(data, "", "\t")
	if err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".queue-*")
	if err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("queue: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("queue: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	return nil
}

// commit saves the next state, and replaces the state in memory only when the save worked.
func (s *Store) commit(next fileData) error {
	if err := s.save(next); err != nil {
		return err
	}
	s.data = next
	for ch := range s.subs.All() {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return nil
}

// snapshot copies the state so a change can be dropped.
func (s *Store) snapshot() fileData {
	next := s.data
	next.Tasks = make([]Task, len(s.data.Tasks))
	for i, t := range s.data.Tasks {
		next.Tasks[i] = clone(t)
	}
	return next
}

func clone(t Task) Task {
	t.Repos = slices.Clone(t.Repos)
	if t.Started != nil {
		v := *t.Started
		t.Started = &v
	}
	if t.Finished != nil {
		v := *t.Finished
		t.Finished = &v
	}
	if t.Result != nil {
		v := *t.Result
		v.Branches = slices.Clone(v.Branches)
		t.Result = &v
	}
	return t
}

func find(tasks []Task, id int) int {
	return slices.IndexFunc(tasks, func(t Task) bool { return t.ID == id })
}

// Add stores a new task. It sets the id, the place in the queue and the times.
func (s *Store) Add(t Task) (Task, error) {
	t.Title = strings.TrimSpace(t.Title)
	t.Repo = strings.TrimSpace(t.Repo)
	if t.Title == "" {
		return Task{}, errors.New("a task needs a title")
	}
	if t.Repo == "" {
		return Task{}, errors.New("a task needs a repo")
	}
	switch t.Status {
	case "":
		t.Status = StatusQueued
	case StatusQueued, StatusHeld:
	default:
		return Task{}, fmt.Errorf("a new task is queued or held, not %q", t.Status)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapshot()
	now := time.Now().UTC()
	t = clone(t)
	t.ID = next.NextID
	t.Seq = next.NextSeq
	t.Created, t.Updated = now, now
	next.NextID++
	next.NextSeq++
	next.Tasks = append(next.Tasks, t)
	if err := s.commit(next); err != nil {
		return Task{}, err
	}
	return clone(t), nil
}

// Get returns a copy of one task.
func (s *Store) Get(id int) (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := find(s.data.Tasks, id)
	if i < 0 {
		return Task{}, false
	}
	return clone(s.data.Tasks[i]), true
}

// rank sorts the groups of List: running, then waiting, then ended.
func rank(t Task) int {
	switch {
	case t.Status == StatusRunning:
		return 0
	case t.Status.Terminal():
		return 2
	}
	return 1
}

func ended(t Task) time.Time {
	if t.Finished != nil {
		return *t.Finished
	}
	return t.Updated
}

// List returns copies: running tasks, then the waiting tasks in run order, then ended tasks with the newest first.
func (s *Store) List() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.snapshot().Tasks
	slices.SortStableFunc(out, func(a, b Task) int {
		if c := cmp.Compare(rank(a), rank(b)); c != 0 {
			return c
		}
		if rank(a) == 2 {
			return ended(b).Compare(ended(a))
		}
		return runOrder(a, b)
	})
	return out
}

func runOrder(a, b Task) int {
	if c := cmp.Compare(b.Priority, a.Priority); c != 0 {
		return c
	}
	return cmp.Compare(a.Seq, b.Seq)
}

// Next returns the queued task that runs first. It skips held tasks.
func (s *Store) Next() (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	best := -1
	for i, t := range s.data.Tasks {
		if t.Status != StatusQueued {
			continue
		}
		if best < 0 || runOrder(t, s.data.Tasks[best]) < 0 {
			best = i
		}
	}
	if best < 0 {
		return Task{}, false
	}
	return clone(s.data.Tasks[best]), true
}

// Update applies fn to a copy of a task and stores the result. An error from fn leaves the task as it was.
func (s *Store) Update(id int, fn func(*Task) error) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update(id, fn)
}

func (s *Store) update(id int, fn func(*Task) error) (Task, error) {
	next := s.snapshot()
	i := find(next.Tasks, id)
	if i < 0 {
		return Task{}, fmt.Errorf("task %d: %w", id, ErrNotFound)
	}
	t := &next.Tasks[i]
	if err := fn(t); err != nil {
		return Task{}, err
	}
	t.ID = id
	t.Updated = time.Now().UTC()
	if err := s.commit(next); err != nil {
		return Task{}, err
	}
	return clone(*t), nil
}

// Delete removes a task that does not run.
func (s *Store) Delete(id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapshot()
	i := find(next.Tasks, id)
	if i < 0 {
		return fmt.Errorf("task %d: %w", id, ErrNotFound)
	}
	if next.Tasks[i].Status == StatusRunning {
		return fmt.Errorf("task %d: %w", id, ErrRunning)
	}
	next.Tasks = slices.Delete(next.Tasks, i, i+1)
	return s.commit(next)
}

// MoveTop makes a waiting task the first in run order.
func (s *Store) MoveTop(id int) (Task, error) { return s.move(id, true) }

// MoveBottom makes a waiting task the last in run order.
func (s *Store) MoveBottom(id int) (Task, error) { return s.move(id, false) }

func (s *Store) move(id int, top bool) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update(id, func(t *Task) error {
		if t.Status != StatusQueued && t.Status != StatusHeld {
			return fmt.Errorf("task %d is %s; only a queued or held task has a place in the queue", id, t.Status)
		}
		for _, other := range s.data.Tasks {
			waiting := other.Status == StatusQueued || other.Status == StatusHeld
			if !waiting || other.ID == id {
				continue
			}
			if top {
				t.Priority = max(t.Priority, other.Priority)
				t.Seq = min(t.Seq, other.Seq-1)
			} else {
				t.Priority = min(t.Priority, other.Priority)
				t.Seq = max(t.Seq, other.Seq+1)
			}
		}
		return nil
	})
}

// FindExternal returns the task a source made for an external id, in any status.
func (s *Store) FindExternal(source, externalID string) (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.data.Tasks {
		if t.Source == source && t.ExternalID == externalID {
			return clone(t), true
		}
	}
	return Task{}, false
}

// Subscribe returns a channel that gets a signal after each change. cancel ends the subscription.
func (s *Store) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.subs.Add(ch)
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		s.subs.Remove(ch)
		s.mu.Unlock()
	}
}
