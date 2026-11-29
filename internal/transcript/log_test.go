package transcript

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func open(t *testing.T) *Log {
	t.Helper()
	l, err := Open(filepath.Join(t.TempDir(), "tasks", "1", "transcript.jsonl"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestAppendReadReopen(t *testing.T) {
	l := open(t)
	first, err := l.Append(Event{Kind: KindSystem, Text: "start"})
	require.NoError(t, err)
	assert.Equal(t, 1, first.Seq)
	assert.False(t, first.Time.IsZero())
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	second, err := l.Append(Event{Kind: KindToolCall, Name: "shell", Text: "ls", Time: fixed, Data: map[string]any{"id": "a"}})
	require.NoError(t, err)
	assert.Equal(t, 2, second.Seq)
	assert.True(t, second.Time.Equal(fixed))

	all, err := l.Read(0)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, "shell", all[1].Name)
	assert.Equal(t, "a", all[1].Data["id"])
	tail, err := l.Read(1)
	require.NoError(t, err)
	require.Len(t, tail, 1)
	assert.Equal(t, 2, tail[0].Seq)

	require.NoError(t, l.Close())
	require.NoError(t, l.Close(), "a second close is not an error")
	_, err = l.Append(Event{Kind: KindSystem})
	require.ErrorIs(t, err, ErrClosed)

	again, err := Open(l.Path())
	require.NoError(t, err)
	defer again.Close()
	third, err := again.Append(Event{Kind: KindSystem, Text: "next attempt"})
	require.NoError(t, err)
	assert.Equal(t, 3, third.Seq, "the sequence continues after a reopen")

	fromFile, err := ReadFile(l.Path(), 2)
	require.NoError(t, err)
	require.Len(t, fromFile, 1)
	assert.Equal(t, "next attempt", fromFile[0].Text)
}

func TestOpenErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.jsonl")
	require.NoError(t, os.WriteFile(bad, []byte("{\"seq\":1,\"kind\":\"system\"}\nnot json\n"), 0o644))
	_, err := Open(bad)
	require.ErrorContains(t, err, "line 2 does not parse")

	half := filepath.Join(dir, "half.jsonl")
	require.NoError(t, os.WriteFile(half, []byte("{\"seq\":1,\"kind\":\"system\"}\n{\"seq\":2,\"ki"), 0o644))
	_, err = Open(half)
	require.ErrorContains(t, err, "line 2 does not parse")
	events, err := ReadFile(half, 0)
	require.NoError(t, err, "a reader skips the line a writer has not finished")
	assert.Len(t, events, 1)

	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	_, err = Open(filepath.Join(file, "sub", "t.jsonl"))
	require.Error(t, err)
	_, err = Open(dir)
	require.Error(t, err, "a directory is not a transcript")
	_, err = ReadFile(dir, 0)
	require.Error(t, err)

	events, err = ReadFile(filepath.Join(dir, "missing.jsonl"), 0)
	require.NoError(t, err)
	assert.Empty(t, events)
}

func TestLargeEvent(t *testing.T) {
	l := open(t)
	big := strings.Repeat("0123456789", 300_000)
	_, err := l.Append(Event{Kind: KindToolResult, Text: big})
	require.NoError(t, err)
	events, err := l.Read(0)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, len(big), len(events[0].Text))
}

func TestFollowStoredThenLive(t *testing.T) {
	l := open(t)
	const stored, live = 5, 300
	for range stored {
		l.Add(KindAgent, "stored")
	}
	var mu sync.Mutex
	var seen []int
	done := make(chan error, 1)
	go func() {
		done <- l.Follow(context.Background(), 2, func(e Event) error {
			mu.Lock()
			seen = append(seen, e.Seq)
			mu.Unlock()
			return nil
		})
	}()
	var writers sync.WaitGroup
	for range 3 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for range live / 3 {
				l.Add(KindAgent, "live")
			}
		}()
	}
	writers.Wait()
	require.NoError(t, l.Close())
	select {
	case err := <-done:
		require.NoError(t, err, "Follow returns nil when the log closes")
	case <-time.After(20 * time.Second):
		t.Fatal("Follow did not return after Close")
	}
	require.Len(t, seen, stored-2+live)
	for i, seq := range seen {
		require.Equal(t, i+3, seq, "events arrive in order, with no gap and no repeat")
	}
}

func TestFollowStops(t *testing.T) {
	l := open(t)
	l.Add(KindSystem, "one")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	got := make(chan Event, 1)
	go func() {
		done <- l.Follow(ctx, 0, func(e Event) error {
			got <- e
			return nil
		})
	}()
	<-got
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	boom := errors.New("boom")
	err := l.Follow(context.Background(), 0, func(Event) error { return boom })
	require.ErrorIs(t, err, boom)

	require.NoError(t, os.Remove(l.Path()))
	require.NoError(t, os.Mkdir(l.Path(), 0o755))
	err = l.Follow(context.Background(), 0, func(Event) error { return nil })
	require.Error(t, err, "a read failure ends Follow")
}

func TestAddReportsLostEvent(t *testing.T) {
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	defer slog.SetDefault(old)

	l := open(t)
	require.NoError(t, l.Close())
	l.Add(KindError, "nobody hears this")
	assert.Contains(t, out.String(), "transcript event lost")
	assert.Contains(t, out.String(), l.Path())
}

func TestAppendWriteFailure(t *testing.T) {
	l := open(t)
	require.NoError(t, l.file.Close())
	_, err := l.Append(Event{Kind: KindSystem})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrClosed)
	_, err = l.Append(Event{Kind: KindSystem, Data: map[string]any{"bad": make(chan int)}})
	require.Error(t, err, "an event that does not encode is an error")
}

func TestTruncate(t *testing.T) {
	assert.Equal(t, "short", Truncate("short", 10))
	assert.Equal(t, "exact", Truncate("exact", 5))
	assert.Equal(t, "abc\n… [truncated 3 bytes]", Truncate("abcdef", 3))
	// The limit falls inside a character of a few bytes. The cut moves back to its start.
	assert.Equal(t, "a\n… [truncated 6 bytes]", Truncate("a日本", 3))
}
