package source

import (
	"context"
	_ "embed"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
)

//go:embed testdata/records.json
var records []byte

func newPoller(t *testing.T, out func() ([]byte, error)) *Poller {
	t.Helper()
	store, err := queue.Open(filepath.Join(t.TempDir(), "queue.json"))
	require.NoError(t, err)
	cfg := &config.Config{
		Repos:  []config.Repo{{Name: "app"}, {Name: "lib"}},
		Agents: []config.Agent{{Name: "slh", Default: true}, {Name: "other"}},
	}
	return &Poller{
		Source: config.Source{Name: "jira", Interval: time.Hour, Argv: []string{"list"}, Repo: "app", Priority: 2},
		Cfg:    cfg,
		Store:  store,
		Exec:   func(context.Context, []string) ([]byte, error) { return out() },
	}
}

func TestOnceAddsEachRecordOneTime(t *testing.T) {
	p := newPoller(t, func() ([]byte, error) { return records, nil })
	added, err := p.Once(context.Background())
	assert.Equal(t, 2, added)
	require.ErrorContains(t, err, `record ABC-3: the repository "nope" is not in the configuration`)
	require.ErrorContains(t, err, `record ABC-4: the agent "nope" is not in the configuration`)

	first, ok := p.Store.FindExternal("jira", "ABC-1")
	require.True(t, ok)
	assert.Equal(t, "Crash on empty input", first.Title)
	assert.Equal(t, "Steps:\n1. run it", first.Body)
	assert.Equal(t, "https://tracker.example.test/ABC-1", first.URL)
	assert.Equal(t, "app", first.Repo, "the source gives the default repository")
	assert.Equal(t, 2, first.Priority)
	assert.Equal(t, queue.StatusQueued, first.Status)

	second, ok := p.Store.FindExternal("jira", "42")
	require.True(t, ok)
	assert.Equal(t, "lib", second.Repo)
	assert.Equal(t, "other", second.Agent)
	assert.Equal(t, 7, second.Priority)

	// A second poll sees the same list. An ended task is not made again.
	_, err = p.Store.Update(first.ID, func(t *queue.Task) error { t.Status = queue.StatusDone; return nil })
	require.NoError(t, err)
	added, _ = p.Once(context.Background())
	assert.Zero(t, added)
	assert.Len(t, p.Store.List(), 2)

	status := p.Status()
	assert.Equal(t, "jira", status.Name)
	assert.Equal(t, "1h0m0s", status.Interval)
	assert.Equal(t, 2, status.Added)
	assert.NotNil(t, status.LastRun)
	assert.Contains(t, status.LastError, "ABC-3")
}

func TestOnceFailures(t *testing.T) {
	p := newPoller(t, func() ([]byte, error) { return nil, errors.New("tracker is down") })
	_, err := p.Once(context.Background())
	require.ErrorContains(t, err, "tracker is down")
	assert.Equal(t, "tracker is down", p.Status().LastError)

	p.Exec = func(context.Context, []string) ([]byte, error) { return []byte("<html>"), nil }
	_, err = p.Once(context.Background())
	require.ErrorContains(t, err, "not a JSON array of records")

	p.Exec = func(context.Context, []string) ([]byte, error) { return []byte("[]"), nil }
	added, err := p.Once(context.Background())
	require.NoError(t, err)
	assert.Zero(t, added)
	assert.Empty(t, p.Status().LastError, "a poll that works clears the last error")
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		`[{"title":"no id"}]`:               "record 0: the id must be a string or a number",
		`[{"id":true,"title":"x"}]`:         "record 0: the id must be a string or a number",
		`[{"id":" ","title":"x"}]`:          "record 0: the id is empty",
		`[{"id":"A","title":"x"},{"id":2}]`: "record 1 (id 2): the title is empty",
		`{"id":"A","title":"x"}`:            "not a JSON array of records",
	}
	for in, want := range cases {
		_, err := Parse([]byte(in))
		require.ErrorContains(t, err, want, in)
	}
	got, err := Parse([]byte(" [] \n"))
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestRealCommand(t *testing.T) {
	p := newPoller(t, nil)
	p.Exec = nil
	p.Source.Argv = []string{"cat", "testdata/records.json"}
	added, _ := p.Once(context.Background())
	assert.Equal(t, 2, added)

	p.Source.Argv = []string{"sh", "-c", "echo broken >&2; exit 4"}
	_, err := p.Once(context.Background())
	require.ErrorContains(t, err, "exit status 4: broken")
}

func TestLoopPollsOnTheInterval(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	p := newPoller(t, func() ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return nil, errors.New("first poll fails")
		}
		return records, nil
	})
	p.Source.Interval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Loop(ctx)
	}()
	require.Eventually(t, func() bool { return len(p.Store.List()) == 2 }, 10*time.Second, 5*time.Millisecond,
		"a failed poll does not end the loop")
	cancel()
	<-done
}
