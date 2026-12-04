// Package queue holds the task model and the file-backed task store.
package queue

import (
	"encoding/json"
	"time"
)

// Status is the place of a task in its life cycle.
type Status string

const (
	// StatusQueued waits for the runner.
	StatusQueued Status = "queued"
	// StatusHeld stays in the queue, and the runner skips it.
	StatusHeld Status = "held"
	// StatusRunning has a sandbox right now.
	StatusRunning Status = "running"
	// StatusDone means the agent declared the task complete.
	StatusDone Status = "done"
	// StatusGaveUp means the agent declared that it cannot complete the task.
	StatusGaveUp Status = "gave_up"
	// StatusFailed means the run ended with no declaration from the agent.
	StatusFailed Status = "failed"
	// StatusCancelled means the user stopped the task.
	StatusCancelled Status = "cancelled"
)

// Outcome values for Result.Outcome.
const (
	OutcomeDone      = "done"
	OutcomeGaveUp    = "gave_up"
	OutcomeNoOutcome = "no_outcome"
	OutcomeTimeout   = "timeout"
	OutcomeBudget    = "budget"
	OutcomeCancelled = "cancelled"
	OutcomeError     = "error"
)

// Task is one unit of work for one agent run.
type Task struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
	// Repo names the configured repository that receives the task branch.
	Repo string `json:"repo"`
	// Base is the branch the task branch starts from. Empty means the base of the repository.
	Base string `json:"base,omitempty"`
	// Repos names more configured repositories in the workspace. Each gets the task branch, like Repo.
	Repos []string `json:"repos,omitempty"`
	// Agent names a configured agent. Empty means the default agent.
	Agent    string `json:"agent,omitempty"`
	Priority int    `json:"priority"`
	// Seq orders tasks of equal priority. The lowest value runs first.
	Seq    int64  `json:"seq"`
	Status Status `json:"status"`
	// Source names the polled list that made the task. Empty means a person added it.
	Source     string `json:"source,omitempty"`
	ExternalID string `json:"external_id,omitempty"`
	URL        string `json:"url,omitempty"`
	// Branch is the task branch in the store repository.
	Branch   string     `json:"branch,omitempty"`
	Attempts int        `json:"attempts"`
	Note     string     `json:"note,omitempty"`
	Created  time.Time  `json:"created"`
	Updated  time.Time  `json:"updated"`
	Started  *time.Time `json:"started,omitempty"`
	Finished *time.Time `json:"finished,omitempty"`
	Result   *Result    `json:"result,omitempty"`
}

// Result records how the last run of a task ended.
type Result struct {
	Outcome string `json:"outcome"`
	// Summary is the text the agent gave with its declaration.
	Summary string `json:"summary,omitempty"`
	// Detail is the explanation the daemon adds.
	Detail string `json:"detail,omitempty"`
	// Head is the commit of the task branch in Repo after the run.
	Head string `json:"head,omitempty"`
	// Commits counts the commits the task branches of all repositories have over their bases.
	Commits int `json:"commits"`
	// Branches holds the task branch of each repository of the workspace, Repo first.
	Branches []BranchResult `json:"branches,omitempty"`
	// Salvaged is true when the shim committed or pushed work the agent left behind.
	Salvaged     bool  `json:"salvaged,omitempty"`
	ExitCode     int   `json:"exit_code"`
	Iterations   int   `json:"iterations"`
	LLMRequests  int   `json:"llm_requests"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// BranchResult is the task branch of one repository after a run.
type BranchResult struct {
	Repo    string `json:"repo"`
	Base    string `json:"base"`
	Head    string `json:"head,omitempty"`
	Commits int    `json:"commits"`
}

// Workspace returns Repo and then Repos.
func (t Task) Workspace() []string {
	return append([]string{t.Repo}, t.Repos...)
}

// UnmarshalJSON also reads read_repos, the name an older daemon wrote for Repos.
func (t *Task) UnmarshalJSON(data []byte) error {
	type plain Task
	var in struct {
		plain
		ReadRepos []string `json:"read_repos"`
	}
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	*t = Task(in.plain)
	if len(t.Repos) == 0 {
		t.Repos = in.ReadRepos
	}
	return nil
}

// Terminal reports whether a status ends a run.
func (s Status) Terminal() bool {
	switch s {
	case StatusDone, StatusGaveUp, StatusFailed, StatusCancelled:
		return true
	}
	return false
}
