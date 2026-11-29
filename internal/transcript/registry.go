// registry.go holds Registry.

package transcript

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
)

// Registry keeps the transcripts of all tasks under one directory. It knows which of them a run is writing now.
type Registry struct {
	dir  string
	mu   sync.Mutex
	live map[int]*Log
}

// NewRegistry makes a registry for a directory.
func NewRegistry(dir string) *Registry {
	return &Registry{dir: dir, live: map[int]*Log{}}
}

// Path returns the transcript file of a task.
func (r *Registry) Path(id int) string {
	return filepath.Join(r.dir, strconv.Itoa(id), "transcript.jsonl")
}

// Open starts the writing of a transcript for one run. The events of earlier runs stay in the file.
func (r *Registry) Open(id int) (*Log, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.live[id]; ok {
		return nil, fmt.Errorf("transcript: task %d already has a run that writes", id)
	}
	log, err := Open(r.Path(id))
	if err != nil {
		return nil, err
	}
	r.live[id] = log
	return log, nil
}

// Close ends the writing of a transcript.
func (r *Registry) Close(id int) error {
	r.mu.Lock()
	log, ok := r.live[id]
	delete(r.live, id)
	r.mu.Unlock()
	if !ok {
		return nil
	}
	return log.Close()
}

func (r *Registry) get(id int) (*Log, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	log, ok := r.live[id]
	return log, ok
}

// Read returns the stored events of a task after a sequence number.
func (r *Registry) Read(id, after int) ([]Event, error) {
	if log, ok := r.get(id); ok {
		return log.Read(after)
	}
	return ReadFile(r.Path(id), after)
}

// Follow calls fn for each event of a task after a sequence number. While a run writes the transcript it waits for more, and it returns when that run ends. For a task with no run it returns after the stored events.
func (r *Registry) Follow(ctx context.Context, id, after int, fn func(Event) error) error {
	if log, ok := r.get(id); ok {
		return log.Follow(ctx, after, fn)
	}
	events, err := ReadFile(r.Path(id), after)
	if err != nil {
		return err
	}
	for _, e := range events {
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}
