// log.go holds ErrClosed.

package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"
)

// ErrClosed means that the log takes no more events.
var ErrClosed = errors.New("transcript is closed")

// Log is the transcript of one task. It is one file with one JSON event per line.
type Log struct {
	mu     sync.Mutex
	path   string
	file   *os.File
	seq    int
	closed bool
	// wake is closed and replaced on each change, so a follower can wait for the next one.
	wake chan struct{}
}

// Open opens a transcript for append, and continues the sequence of the events already there.
func Open(path string) (*Log, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("transcript: %w", err)
	}
	events, err := readEvents(path, 0, true)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("transcript: %w", err)
	}
	l := &Log{path: path, file: file, wake: make(chan struct{})}
	if n := len(events); n > 0 {
		l.seq = events[n-1].Seq
	}
	return l, nil
}

// Path returns the file of the log.
func (l *Log) Path() string { return l.path }

// Append stores one event and wakes the followers. It sets the sequence number, and the time when that is zero.
func (l *Log) Append(e Event) (Event, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return Event{}, ErrClosed
	}
	e.Seq = l.seq + 1
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return Event{}, fmt.Errorf("transcript: %w", err)
	}
	// One write per line, so a reader never takes half a line for a whole one.
	if _, err := l.file.Write(append(line, '\n')); err != nil {
		return Event{}, fmt.Errorf("transcript: %s: %w", l.path, err)
	}
	l.seq = e.Seq
	close(l.wake)
	l.wake = make(chan struct{})
	return e, nil
}

// Add stores an event of a kind with a text. A failure goes to the daemon log, because the callers cannot act on it.
func (l *Log) Add(kind, text string) {
	if _, err := l.Append(Event{Kind: kind, Text: text}); err != nil {
		slog.Error("transcript event lost", "path", l.path, "kind", kind, "error", err)
	}
}

// Read returns the events with a sequence number greater than after.
func (l *Log) Read(after int) ([]Event, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return readEvents(l.path, after, true)
}

// Follow calls fn for each event after a sequence number: the stored events first, then each new one. It returns nil when the log closes.
func (l *Log) Follow(ctx context.Context, after int, fn func(Event) error) error {
	for {
		l.mu.Lock()
		events, err := readEvents(l.path, after, true)
		closed, wake := l.closed, l.wake
		l.mu.Unlock()
		if err != nil {
			return err
		}
		for _, e := range events {
			if err := fn(e); err != nil {
				return err
			}
			after = e.Seq
		}
		if closed {
			return nil
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close ends the log. The followers get the last events and return.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	close(l.wake)
	return l.file.Close()
}

// ReadFile returns the events of a transcript that no Log has open. A missing file has no events.
func ReadFile(path string, after int) ([]Event, error) {
	return readEvents(path, after, false)
}

// readEvents parses a transcript file. strict makes a last line with no newline an error. Without it that line is skipped, because a writer can be in the middle of it.
func readEvents(path string, after int, strict bool) ([]Event, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("transcript: %w", err)
	}
	defer file.Close()
	var events []Event
	reader := bufio.NewReader(file)
	for number := 1; ; number++ {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("transcript: %s: %w", path, err)
		}
		complete := err == nil
		line = bytes.TrimSpace(line)
		if len(line) > 0 && (complete || strict) {
			var e Event
			if jerr := json.Unmarshal(line, &e); jerr != nil {
				return nil, fmt.Errorf("transcript: %s line %d does not parse: %w", path, number, jerr)
			}
			if e.Seq > after {
				events = append(events, e)
			}
		}
		if !complete {
			return events, nil
		}
	}
}

// Truncate cuts a text to a byte limit on a character border, and adds a says
// how many bytes it cut.
func Truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return fmt.Sprintf("%s\n… [truncated %d bytes]", text[:cut], len(text)-cut)
}
