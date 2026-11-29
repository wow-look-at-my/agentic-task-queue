package cli

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
	"github.com/wow-look-at-my/agentic-task-queue/internal/source"
)

//go:embed testdata/github-issues.json
var githubIssues string

//go:embed testdata/jira-search.json
var jiraSearch string

// needAPICLI fails the test when api-cli is missing. The configs this repository ships are api-cli configs, so their tests run the real program.
func needAPICLI(t *testing.T) {
	t.Helper()
	_, err := exec.LookPath("api-cli")
	require.NoError(t, err, "api-cli is not on PATH; install it: curl -fsSL https://apt.pazer.build/api-cli/install.sh | sudo sh && sudo apt-get install api-cli")
}

// asset returns the path of a shipped config in the source tree.
func asset(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("assets", name))
	require.NoError(t, err)
	return path
}

// tracker is a fake issue tracker. It records each request.
type tracker struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	url      string
}

func newTracker(t *testing.T, answer func(r *http.Request) string) *tracker {
	t.Helper()
	tr := &tracker{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		tr.mu.Lock()
		tr.requests = append(tr.requests, r.Clone(context.Background()))
		tr.bodies = append(tr.bodies, string(body))
		tr.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer(r))
	}))
	t.Cleanup(srv.Close)
	tr.url = srv.URL
	return tr
}

func (tr *tracker) last() (*http.Request, string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.requests[len(tr.requests)-1], tr.bodies[len(tr.bodies)-1]
}

// hookEnv is what an on-finish command gets for an ended task.
func hookEnv(t *testing.T, externalID string) {
	t.Helper()
	for name, value := range map[string]string{
		"ATQ_TASK_ID": "3", "ATQ_OUTCOME": "done", "ATQ_BRANCH": "atq/3-crash-on-empty-input",
		"ATQ_COMMITS": "2", "ATQ_SUMMARY": "added a check for empty input", "ATQ_EXTERNAL_ID": externalID,
	} {
		t.Setenv(name, value)
	}
}

func newPoller(t *testing.T, argv ...string) *source.Poller {
	t.Helper()
	store, err := queue.Open(filepath.Join(t.TempDir(), "queue.json"))
	require.NoError(t, err)
	cfg := &config.Config{Repos: []config.Repo{{Name: "app"}}, Agents: []config.Agent{{Name: "slh", Default: true}}}
	return &source.Poller{Source: config.Source{Name: "tracker", Interval: time.Minute, Repo: "app", Argv: argv}, Cfg: cfg, Store: store}
}

func TestGitHubIssuesBecomeTasks(t *testing.T) {
	needAPICLI(t)
	github := newTracker(t, func(r *http.Request) string {
		if r.Method == http.MethodPost {
			return `{"id": 55, "html_url": "https://github.example.test/acme/app/issues/7#issuecomment-55"}`
		}
		return githubIssues
	})
	t.Setenv("GITHUB_API_URL", github.url)
	t.Setenv("GITHUB_TOKEN", "gh-token")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")

	poller := newPoller(t, "api-cli", "--quiet", "--config", asset(t, "github-issues.xml"), "issues", "acme/app", "--label", "agent")
	added, err := poller.Once(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, added, "the pull request in the list is not a task")

	request, _ := github.last()
	assert.Equal(t, "/repos/acme/app/issues", request.URL.Path)
	assert.Equal(t, "agent", request.URL.Query().Get("labels"))
	assert.Equal(t, "open", request.URL.Query().Get("state"))
	assert.Equal(t, "Bearer gh-token", request.Header.Get("Authorization"))

	first, ok := poller.Store.FindExternal("tracker", "acme/app#7")
	require.True(t, ok)
	assert.Equal(t, "Crash on empty input", first.Title)
	assert.Equal(t, "Steps:\n1. run it with no input", first.Body)
	assert.Equal(t, "https://github.example.test/acme/app/issues/7", first.URL)
	assert.Equal(t, "app", first.Repo)
	second, ok := poller.Store.FindExternal("tracker", "acme/app#9")
	require.True(t, ok)
	assert.Empty(t, second.Body)

	// The report command is an on-finish command. It writes the result back to the issue.
	hookEnv(t, "acme/app#7")
	out, err := exec.Command("api-cli", "--quiet", "--config", asset(t, "github-issues.xml"), "report").CombinedOutput()
	require.NoError(t, err, string(out))
	request, body := github.last()
	assert.Equal(t, http.MethodPost, request.Method)
	assert.Equal(t, "/repos/acme/app/issues/7/comments", request.URL.Path)
	var comment struct{ Body string }
	require.NoError(t, json.Unmarshal([]byte(body), &comment))
	assert.Equal(t, "agentic-task-queue ran this as task 3. Outcome: done.\n\nBranch `atq/3-crash-on-empty-input` holds 2 commits.\n\nadded a check for empty input", comment.Body)

	t.Setenv("ATQ_EXTERNAL_ID", "not-an-issue")
	out, err = exec.Command("api-cli", "--quiet", "--config", asset(t, "github-issues.xml"), "report").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "ATQ_EXTERNAL_ID must be owner/name#number")
}

func TestJiraIssuesBecomeTasks(t *testing.T) {
	needAPICLI(t)
	jira := newTracker(t, func(r *http.Request) string {
		if r.Method == http.MethodPost {
			return `{"id": "20001"}`
		}
		return jiraSearch
	})
	t.Setenv("JIRA_URL", jira.url+"/")
	t.Setenv("JIRA_EMAIL", "bot@example.test")
	t.Setenv("JIRA_API_TOKEN", "jira-token")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")

	poller := newPoller(t, "api-cli", "--quiet", "--config", asset(t, "jira.xml"), "issues", "--jql", "project = ABC AND labels = agent")
	added, err := poller.Once(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, added)

	request, _ := jira.last()
	assert.Equal(t, "/rest/api/2/search/jql", request.URL.Path)
	assert.Equal(t, "project = ABC AND labels = agent", request.URL.Query().Get("jql"))
	assert.Equal(t, "summary,description", request.URL.Query().Get("fields"))
	assert.Equal(t, "50", request.URL.Query().Get("maxResults"))
	assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("bot@example.test:jira-token")), request.Header.Get("Authorization"))

	first, ok := poller.Store.FindExternal("tracker", "ABC-1")
	require.True(t, ok)
	assert.Equal(t, "Login page shows a blank error", first.Title)
	assert.Equal(t, "The error text is missing.\n\nExpected: the reason.", first.Body)
	assert.Equal(t, jira.url+"/browse/ABC-1", first.URL)
	second, ok := poller.Store.FindExternal("tracker", "ABC-2")
	require.True(t, ok)
	assert.Empty(t, second.Body)

	hookEnv(t, "ABC-1")
	out, err := exec.Command("api-cli", "--quiet", "--config", asset(t, "jira.xml"), "report").CombinedOutput()
	require.NoError(t, err, string(out))
	request, body := jira.last()
	assert.Equal(t, http.MethodPost, request.Method)
	assert.Equal(t, "/rest/api/2/issue/ABC-1/comment", request.URL.Path)
	assert.Contains(t, body, "ran this as task 3. Outcome: done.")
	assert.Contains(t, body, "added a check for empty input")

	// A missing setting stops the command before any request.
	t.Setenv("JIRA_API_TOKEN", "")
	out, err = exec.Command("api-cli", "--quiet", "--config", asset(t, "jira.xml"), "issues", "--jql", "x").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "JIRA_API_TOKEN is not set")
}

func TestInstallCLI(t *testing.T) {
	dir, bin := t.TempDir(), filepath.Join(t.TempDir(), "bin")
	var out strings.Builder
	rootCmd.SetOut(&out)
	defer rootCmd.SetOut(nil)
	rootCmd.SetArgs([]string{"install-cli", "--dir", dir, "--bin", bin})
	require.NoError(t, rootCmd.ExecuteContext(context.Background()))
	for _, name := range []string{"atq.xml", "github-issues.xml", "jira.xml"} {
		assert.FileExists(t, filepath.Join(dir, name))
		assert.Contains(t, out.String(), "wrote "+filepath.Join(dir, name))
	}
	script, err := os.ReadFile(filepath.Join(bin, "atq"))
	require.NoError(t, err)
	assert.Contains(t, string(script), "exec api-cli --config '"+filepath.Join(dir, "atq.xml")+"'")
	info, err := os.Stat(filepath.Join(bin, "atq"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o100, "the atq command is executable")

	rootCmd.SetArgs([]string{"install-cli", "--dir", dir, "--bin", bin})
	require.ErrorContains(t, rootCmd.ExecuteContext(context.Background()), "is already there; pass --force")
	rootCmd.SetArgs([]string{"install-cli", "--dir", dir, "--bin", bin, "--force"})
	require.NoError(t, rootCmd.ExecuteContext(context.Background()))

	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	require.Error(t, installCLI(filepath.Join(file, "sub"), bin, true, io.Discard), "a directory that cannot exist is an error")
}
