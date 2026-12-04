// hooks.go holds hooks.

package runner

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// hooks runs the on-finish commands for a task that ended: the commands of its source first, then the global ones. A failure is written down, and the other commands still run.
func (r *Runner) hooks(ctx context.Context, task queue.Task, log *transcript.Log) {
	var commands [][]string
	if source, ok := r.Cfg.Source(task.Source); ok {
		commands = append(commands, source.OnFinish...)
	}
	commands = append(commands, r.Cfg.OnFinish...)
	if len(commands) == 0 {
		return
	}
	env := append(os.Environ(), hookEnv(task, r.Git.Path(task.Repo), r.Logs.Path(task.ID))...)
	for _, argv := range commands {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = env
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			message := fmt.Sprintf("the on-finish command %q failed: %v: %s", strings.Join(argv, " "), err, strings.TrimSpace(out.String()))
			slog.Error(message, "task", task.ID)
			log.Add(transcript.KindError, message)
			continue
		}
		log.Add(transcript.KindSystem, fmt.Sprintf("the on-finish command %q ran", strings.Join(argv, " ")))
	}
}

// hookEnv describes the ended task to an on-finish command.
func hookEnv(task queue.Task, storePath, transcriptPath string) []string {
	result := queue.Result{}
	if task.Result != nil {
		result = *task.Result
	}
	return []string{
		"ATQ_TASK_ID=" + strconv.Itoa(task.ID),
		"ATQ_TITLE=" + task.Title,
		"ATQ_STATUS=" + string(task.Status),
		"ATQ_OUTCOME=" + result.Outcome,
		"ATQ_SUMMARY=" + result.Summary,
		"ATQ_DETAIL=" + result.Detail,
		"ATQ_REPO=" + task.Repo,
		"ATQ_REPOS=" + strings.Join(task.Workspace(), " "),
		"ATQ_BRANCH=" + task.Branch,
		"ATQ_HEAD=" + result.Head,
		"ATQ_COMMITS=" + strconv.Itoa(result.Commits),
		"ATQ_SOURCE=" + task.Source,
		"ATQ_EXTERNAL_ID=" + task.ExternalID,
		"ATQ_URL=" + task.URL,
		"ATQ_STORE=" + storePath,
		"ATQ_TRANSCRIPT=" + transcriptPath,
	}
}
