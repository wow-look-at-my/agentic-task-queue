// Package source turns the output of a polled command into queued tasks.
//
// The command prints a JSON array of records. A program such as api-cli owns the API of the tracker, its credentials and the shape of the answer.
package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
)

// Record is one item of an external list.
type Record struct {
	// ID names the item in its tracker. A task is made one time for each id.
	ID    string
	Title string
	Body  string
	URL   string
	// Repo and Agent replace the defaults of the source when they are set.
	Repo     string
	Agent    string
	Priority *int
}

type rawRecord struct {
	ID       json.RawMessage `json:"id"`
	Title    string          `json:"title"`
	Body     string          `json:"body"`
	URL      string          `json:"url"`
	Repo     string          `json:"repo"`
	Agent    string          `json:"agent"`
	Priority *int            `json:"priority"`
}

// Parse reads the output of a source command. An id can be a string or a number.
func Parse(out []byte) ([]Record, error) {
	var raws []rawRecord
	if err := json.Unmarshal(bytes.TrimSpace(out), &raws); err != nil {
		return nil, fmt.Errorf("the output is not a JSON array of records: %w", err)
	}
	records := make([]Record, 0, len(raws))
	for i, raw := range raws {
		var id string
		if json.Unmarshal(raw.ID, &id) != nil {
			var number json.Number
			if json.Unmarshal(raw.ID, &number) != nil {
				return nil, fmt.Errorf("record %d: the id must be a string or a number", i)
			}
			id = number.String()
		}
		id = strings.TrimSpace(id)
		title := strings.TrimSpace(raw.Title)
		if id == "" {
			return nil, fmt.Errorf("record %d: the id is empty", i)
		}
		if title == "" {
			return nil, fmt.Errorf("record %d (id %s): the title is empty", i, id)
		}
		records = append(records, Record{ID: id, Title: title, Body: raw.Body, URL: raw.URL, Repo: raw.Repo, Agent: raw.Agent, Priority: raw.Priority})
	}
	return records, nil
}

// Status is the state of one poller.
type Status struct {
	Name     string     `json:"name"`
	Interval string     `json:"interval"`
	LastRun  *time.Time `json:"last_run,omitempty"`
	// LastError is the failure of the last poll. It is empty after a poll that worked.
	LastError string `json:"last_error,omitempty"`
	// Added counts the tasks this poller made since the daemon started.
	Added int `json:"added"`
}

// Poller polls one source.
type Poller struct {
	Source config.Source
	Cfg    *config.Config
	Store  *queue.Store
	// Exec runs the command and returns its output. Nil means a real process.
	Exec func(ctx context.Context, argv []string) ([]byte, error)

	mu     sync.Mutex
	status Status
}

func run(ctx context.Context, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w: %s", strings.Join(argv, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// Status returns the state of the poller.
func (p *Poller) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	status := p.status
	status.Name, status.Interval = p.Source.Name, p.Source.Interval.String()
	return status
}

// Once polls one time. It adds a task for each record the queue has not seen, and returns how many it added. A record it cannot use is an error, and the other records are still added.
func (p *Poller) Once(ctx context.Context) (int, error) {
	added, err := p.poll(ctx)
	now := time.Now().UTC()
	p.mu.Lock()
	p.status.LastRun = &now
	p.status.Added += added
	p.status.LastError = ""
	if err != nil {
		p.status.LastError = err.Error()
	}
	p.mu.Unlock()
	return added, err
}

func (p *Poller) poll(ctx context.Context) (int, error) {
	execute := p.Exec
	if execute == nil {
		execute = run
	}
	out, err := execute(ctx, p.Source.Argv)
	if err != nil {
		return 0, err
	}
	records, err := Parse(out)
	if err != nil {
		return 0, err
	}
	added := 0
	var problems []error
	for _, rec := range records {
		if _, seen := p.Store.FindExternal(p.Source.Name, rec.ID); seen {
			continue
		}
		task := queue.Task{
			Title:      rec.Title,
			Body:       rec.Body,
			URL:        rec.URL,
			Repo:       rec.Repo,
			Agent:      rec.Agent,
			Priority:   p.Source.Priority,
			Source:     p.Source.Name,
			ExternalID: rec.ID,
		}
		if task.Repo == "" {
			task.Repo = p.Source.Repo
		}
		if task.Agent == "" {
			task.Agent = p.Source.Agent
		}
		if rec.Priority != nil {
			task.Priority = *rec.Priority
		}
		if _, ok := p.Cfg.Repo(task.Repo); !ok {
			problems = append(problems, fmt.Errorf("record %s: the repository %q is not in the configuration; set repo on the record or on the source", rec.ID, task.Repo))
			continue
		}
		if _, ok := p.Cfg.Agent(task.Agent); !ok {
			problems = append(problems, fmt.Errorf("record %s: the agent %q is not in the configuration", rec.ID, task.Agent))
			continue
		}
		if _, err := p.Store.Add(task); err != nil {
			problems = append(problems, fmt.Errorf("record %s: %w", rec.ID, err))
			continue
		}
		added++
	}
	return added, errors.Join(problems...)
}

// Loop polls now, and then on the interval of the source until ctx ends. The interval is fixed, and a failure never ends the loop.
func (p *Poller) Loop(ctx context.Context) {
	ticker := time.NewTicker(p.Source.Interval)
	defer ticker.Stop()
	for {
		added, err := p.Once(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("source poll failed", "source", p.Source.Name, "error", err)
		}
		if added > 0 {
			slog.Info("source added tasks", "source", p.Source.Name, "added", added)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
