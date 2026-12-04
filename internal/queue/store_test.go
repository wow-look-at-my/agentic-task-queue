package queue

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state", "queue.json")
	s, err := Open(path)
	require.NoError(t, err)
	return s, path
}

func add(t *testing.T, s *Store, title string, priority int) Task {
	t.Helper()
	task, err := s.Add(Task{Title: title, Repo: "app", Priority: priority})
	require.NoError(t, err)
	return task
}

func ids(tasks []Task) []int {
	out := make([]int, len(tasks))
	for i, t := range tasks {
		out[i] = t.ID
	}
	return out
}

func TestOlderFileWithReadRepos(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"next_id":2,"next_seq":2,"tasks":[{"id":1,"title":"old","repo":"app","read_repos":["lib"],"status":"queued"}]}`), 0o644))
	s, err := Open(path)
	require.NoError(t, err)
	task, ok := s.Get(1)
	require.True(t, ok)
	assert.Equal(t, "old", task.Title)
	assert.Equal(t, []string{"lib"}, task.Repos)
	assert.Equal(t, []string{"app", "lib"}, task.Workspace())
}

func TestAddAndReopen(t *testing.T) {
	s, path := open(t)
	first := add(t, s, "  first  ", 0)
	assert.Equal(t, 1, first.ID)
	assert.Equal(t, "first", first.Title)
	assert.Equal(t, StatusQueued, first.Status)
	assert.False(t, first.Created.IsZero())
	held, err := s.Add(Task{Title: "held", Repo: "app", Status: StatusHeld, Repos: []string{"lib"}})
	require.NoError(t, err)
	assert.Equal(t, 2, held.ID)
	require.NoError(t, s.Delete(2))

	again, err := Open(path)
	require.NoError(t, err)
	assert.Equal(t, []int{1}, ids(again.List()))
	third := add(t, again, "third", 0)
	assert.Equal(t, 3, third.ID, "an id is never used again")
}

func TestAddValidation(t *testing.T) {
	s, _ := open(t)
	_, err := s.Add(Task{Title: " ", Repo: "app"})
	require.ErrorContains(t, err, "needs a title")
	_, err = s.Add(Task{Title: "x"})
	require.ErrorContains(t, err, "needs a repo")
	_, err = s.Add(Task{Title: "x", Repo: "app", Status: StatusRunning})
	require.ErrorContains(t, err, `not "running"`)
	assert.Empty(t, s.List())
}

func TestOpenCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.json")
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o644))
	_, err := Open(path)
	require.ErrorContains(t, err, "does not parse")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "{not json", string(raw), "the daemon must not replace a file it cannot read")
}

func TestOpenErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	_, err := Open(filepath.Join(file, "sub", "queue.json"))
	require.Error(t, err)
	_, err = Open(t.TempDir())
	require.Error(t, err, "a directory is not a store file")
}

func TestOrder(t *testing.T) {
	s, _ := open(t)
	low := add(t, s, "low", 0)
	high := add(t, s, "high", 5)
	low2 := add(t, s, "low2", 0)
	held, err := s.Add(Task{Title: "held", Repo: "app", Priority: 9, Status: StatusHeld})
	require.NoError(t, err)

	next, ok := s.Next()
	require.True(t, ok)
	assert.Equal(t, high.ID, next.ID, "a held task is skipped, and the highest priority runs first")
	assert.Equal(t, []int{held.ID, high.ID, low.ID, low2.ID}, ids(s.List()))

	finish := func(id int, status Status, at time.Time) {
		_, err := s.Update(id, func(t *Task) error {
			t.Status = status
			if !at.IsZero() {
				t.Finished = &at
			}
			return nil
		})
		require.NoError(t, err)
	}
	now := time.Now().UTC()
	finish(high.ID, StatusDone, now.Add(-time.Hour))
	finish(low.ID, StatusRunning, time.Time{})
	extra := add(t, s, "extra", 0)
	finish(extra.ID, StatusFailed, now)
	// Running, then waiting in run order, then ended with the newest first.
	assert.Equal(t, []int{low.ID, held.ID, low2.ID, extra.ID, high.ID}, ids(s.List()))

	next, ok = s.Next()
	require.True(t, ok)
	assert.Equal(t, low2.ID, next.ID)
	finish(low2.ID, StatusCancelled, time.Time{})
	_, ok = s.Next()
	assert.False(t, ok, "only a held task is left")
}

func TestMove(t *testing.T) {
	s, _ := open(t)
	a := add(t, s, "a", 0)
	b := add(t, s, "b", 3)
	c := add(t, s, "c", 0)

	_, err := s.MoveTop(c.ID)
	require.NoError(t, err)
	assert.Equal(t, []int{c.ID, b.ID, a.ID}, ids(s.List()))
	_, err = s.MoveTop(c.ID)
	require.NoError(t, err)
	assert.Equal(t, []int{c.ID, b.ID, a.ID}, ids(s.List()), "the first task stays first")

	_, err = s.MoveBottom(c.ID)
	require.NoError(t, err)
	assert.Equal(t, []int{b.ID, a.ID, c.ID}, ids(s.List()))
	_, err = s.MoveBottom(b.ID)
	require.NoError(t, err)
	assert.Equal(t, []int{a.ID, c.ID, b.ID}, ids(s.List()))

	only, _ := open(t)
	single := add(t, only, "single", 2)
	moved, err := only.MoveTop(single.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, moved.Priority)

	_, err = s.Update(a.ID, func(t *Task) error { t.Status = StatusDone; return nil })
	require.NoError(t, err)
	_, err = s.MoveTop(a.ID)
	require.ErrorContains(t, err, "is done")
	_, err = s.MoveBottom(999)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestUpdate(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "x", 0)

	boom := errors.New("boom")
	_, err := s.Update(task.ID, func(t *Task) error {
		t.Title = "changed"
		return boom
	})
	require.ErrorIs(t, err, boom)
	got, _ := s.Get(task.ID)
	assert.Equal(t, "x", got.Title, "a failed update changes nothing")

	updated, err := s.Update(task.ID, func(t *Task) error {
		t.ID = 77
		t.Title = "y"
		t.Result = &Result{Outcome: OutcomeDone}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, task.ID, updated.ID, "the id cannot change")
	assert.Equal(t, "y", updated.Title)
	assert.False(t, updated.Updated.Before(task.Updated))

	_, err = s.Update(999, func(*Task) error { return nil })
	require.ErrorIs(t, err, ErrNotFound)
	_, ok := s.Get(999)
	assert.False(t, ok)
}

func TestDelete(t *testing.T) {
	s, _ := open(t)
	task := add(t, s, "x", 0)
	_, err := s.Update(task.ID, func(t *Task) error { t.Status = StatusRunning; return nil })
	require.NoError(t, err)
	require.ErrorIs(t, s.Delete(task.ID), ErrRunning)
	require.ErrorIs(t, s.Delete(999), ErrNotFound)
	_, err = s.Update(task.ID, func(t *Task) error { t.Status = StatusDone; return nil })
	require.NoError(t, err)
	require.NoError(t, s.Delete(task.ID))
	assert.Empty(t, s.List())
}

func TestFindExternal(t *testing.T) {
	s, _ := open(t)
	_, err := s.Add(Task{Title: "issue", Repo: "app", Source: "jira", ExternalID: "ABC-1"})
	require.NoError(t, err)
	got, ok := s.FindExternal("jira", "ABC-1")
	require.True(t, ok)
	assert.Equal(t, "issue", got.Title)
	_, ok = s.FindExternal("github", "ABC-1")
	assert.False(t, ok)
}

func TestCopiesAreIsolated(t *testing.T) {
	s, _ := open(t)
	now := time.Now().UTC()
	task, err := s.Add(Task{Title: "x", Repo: "app", Repos: []string{"lib"}})
	require.NoError(t, err)
	_, err = s.Update(task.ID, func(t *Task) error {
		t.Started, t.Finished = &now, &now
		t.Result = &Result{Summary: "kept"}
		return nil
	})
	require.NoError(t, err)

	got, _ := s.Get(task.ID)
	got.Repos[0] = "changed"
	got.Result.Summary = "changed"
	*got.Started = now.Add(time.Hour)
	*got.Finished = now.Add(time.Hour)

	fresh, _ := s.Get(task.ID)
	assert.Equal(t, []string{"lib"}, fresh.Repos)
	assert.Equal(t, "kept", fresh.Result.Summary)
	assert.True(t, fresh.Started.Equal(now))
	assert.True(t, fresh.Finished.Equal(now))
}

func TestSubscribe(t *testing.T) {
	s, _ := open(t)
	ch, cancel := s.Subscribe()
	add(t, s, "one", 0)
	add(t, s, "two", 0)
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no signal after a change")
	}
	select {
	case <-ch:
		t.Fatal("two changes while nobody reads give one signal")
	default:
	}
	cancel()
	add(t, s, "three", 0)
	select {
	case <-ch:
		t.Fatal("a cancelled subscription gets no signal")
	default:
	}
}

func TestSaveFailureKeepsMemory(t *testing.T) {
	s, path := open(t)
	kept := add(t, s, "kept", 0)
	// A directory in place of the store file makes the rename fail.
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.MkdirAll(filepath.Join(path, "blocker"), 0o755))

	_, err := s.Add(Task{Title: "lost", Repo: "app"})
	require.Error(t, err)
	_, err = s.Update(kept.ID, func(t *Task) error { t.Title = "changed"; return nil })
	require.Error(t, err)
	require.Error(t, s.Delete(kept.ID))

	tasks := s.List()
	require.Len(t, tasks, 1)
	assert.Equal(t, "kept", tasks[0].Title)
}

func TestConcurrentUse(t *testing.T) {
	s, _ := open(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				task, err := s.Add(Task{Title: "t", Repo: "app"})
				if !assert.NoError(t, err) {
					return
				}
				_, err = s.Update(task.ID, func(t *Task) error { t.Attempts++; return nil })
				assert.NoError(t, err)
				s.List()
				s.Next()
			}
		}()
	}
	wg.Wait()
	assert.Len(t, s.List(), 80)
}

func TestTerminal(t *testing.T) {
	for _, s := range []Status{StatusDone, StatusGaveUp, StatusFailed, StatusCancelled} {
		assert.True(t, s.Terminal(), string(s))
	}
	for _, s := range []Status{StatusQueued, StatusHeld, StatusRunning} {
		assert.False(t, s.Terminal(), string(s))
	}
}
