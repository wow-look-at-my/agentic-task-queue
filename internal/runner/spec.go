// spec.go holds promptData.

package runner

import (
	_ "embed"
	"strings"
	"text/template"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gateway"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gitstore"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
)

//go:embed prompt.txt
var promptText string

//go:embed continue.txt
var continueText string

var (
	promptTemplate   = template.Must(template.New("prompt").Parse(promptText))
	continueTemplate = template.Must(template.New("continue").Parse(continueText))
)

// promptData is what the prompt texts can name.
type promptData struct {
	ID      int
	Title   string
	Body    string
	Repo    string
	Branch  string
	Base    string
	Workdir string
	// Repos holds the other repositories of the workspace.
	Repos      []string
	Submodules bool
	Egress     string
}

func render(t *template.Template, data promptData) string {
	var out strings.Builder
	// The templates read plain fields of a fixed struct, so this cannot fail on real data.
	if err := t.Execute(&out, data); err != nil {
		panic(err)
	}
	return out.String()
}

// spec builds what the shim needs for one run.
func (r *Runner) spec(task queue.Task, agent config.Agent, repos []config.Repo, subs []gitstore.Submodule, base, branch string) gateway.Spec {
	data := promptData{
		ID:         task.ID,
		Title:      task.Title,
		Body:       strings.TrimSpace(task.Body),
		Repo:       task.Repo,
		Branch:     branch,
		Base:       base,
		Workdir:    agent.Workdir,
		Repos:      task.Repos,
		Submodules: len(subs) > 0,
		Egress:     strings.Join(r.Cfg.Egress, ", "),
	}
	var checkouts []gateway.Checkout
	var rewrites []gateway.Rewrite
	rewrite := func(url, repo string) {
		for _, rw := range rewrites {
			if rw.URL == url {
				return
			}
		}
		rewrites = append(rewrites, gateway.Rewrite{URL: url, Repo: repo})
	}
	for _, rp := range repos {
		checkouts = append(checkouts, gateway.Checkout{Repo: rp.Name, URL: rp.Upstream, Depth: rp.Depth})
		if rp.Upstream != "" {
			rewrite(rp.Upstream, rp.Name)
		}
	}
	for _, sub := range subs {
		rewrite(sub.URL, sub.Repo)
	}
	spec := gateway.Spec{
		TaskID:      task.ID,
		Title:       task.Title,
		Prompt:      render(promptTemplate, data),
		Continue:    render(continueTemplate, data),
		Repo:        task.Repo,
		Branch:      branch,
		Base:        base,
		Checkouts:   checkouts,
		Rewrites:    rewrites,
		Workdir:     agent.Workdir,
		Run:         agent.Run,
		ContinueRun: agent.Continue,
		Env:         map[string]string{},
		Iterations:  r.Cfg.Limits.Iterations,
		Proxy:       len(r.Cfg.Egress) > 0,
	}
	for _, e := range agent.Env {
		spec.Env[e.Name] = e.Value
	}
	for _, f := range agent.Files {
		spec.Files = append(spec.Files, gateway.File{Path: f.Path, Content: f.Content})
	}
	return spec
}
