package gitstore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
)

// gitEnv is a git environment that reads no user settings and uses no proxy.
func gitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToLower(key) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test",
	)
}

func tryGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := tryGit(dir, args...)
	require.NoError(t, err, "git %v: %s", args, out)
	return out
}

// commit writes one file and commits it.
func commit(t *testing.T, dir, file, text, subject string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644))
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "--quiet", "-m", subject)
	return git(t, dir, "rev-parse", "HEAD")
}

// newUpstream makes a repository with one commit on the branch main.
func newUpstream(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "--quiet", "--initial-branch=main")
	commit(t, dir, "README.md", "hello\n", "first commit")
	return dir
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "git"))
	require.NoError(t, err)
	return s
}

func TestSyncAndBranches(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	s := newStore(t)
	repo := config.Repo{Name: "app", Upstream: upstream}

	assert.False(t, s.Exists("app"))
	require.NoError(t, s.Sync(ctx, repo))
	assert.True(t, s.Exists("app"))

	base, err := s.BaseBranch(ctx, repo)
	require.NoError(t, err)
	assert.Equal(t, "main", base)
	fixed, err := s.BaseBranch(ctx, config.Repo{Name: "app", Base: "release"})
	require.NoError(t, err)
	assert.Equal(t, "release", fixed)

	mainHead, ok, err := s.Head(ctx, "app", "main")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, git(t, upstream, "rev-parse", "HEAD"), mainHead)

	_, ok, err = s.Head(ctx, "app", "atq/1-fix")
	require.NoError(t, err)
	assert.False(t, ok)

	head, err := s.EnsureBranch(ctx, "app", "atq/1-fix", "main", false)
	require.NoError(t, err)
	assert.Equal(t, mainHead, head)
	ahead, err := s.Ahead(ctx, "app", "main", "atq/1-fix")
	require.NoError(t, err)
	assert.Zero(t, ahead)

	// Work lands on the task branch.
	work := t.TempDir()
	git(t, work, "clone", "--quiet", s.Path("app"), ".")
	git(t, work, "checkout", "--quiet", "atq/1-fix")
	workHead := commit(t, work, "fix.txt", "fixed\n", "fix the bug")
	git(t, work, "push", "--quiet", "origin", "atq/1-fix")

	head, err = s.EnsureBranch(ctx, "app", "atq/1-fix", "main", false)
	require.NoError(t, err)
	assert.Equal(t, workHead, head, "an existing branch keeps its work")
	ahead, err = s.Ahead(ctx, "app", "main", "atq/1-fix")
	require.NoError(t, err)
	assert.Equal(t, 1, ahead)

	review, err := s.Review(ctx, "app", "main", "atq/1-fix")
	require.NoError(t, err)
	assert.Contains(t, review, "fix the bug")
	assert.Contains(t, review, "1 file changed")

	head, err = s.EnsureBranch(ctx, "app", "atq/1-fix", "main", true)
	require.NoError(t, err)
	assert.Equal(t, mainHead, head, "a reset moves the branch back to the base")
}

func TestSyncNeverTouchesTaskBranches(t *testing.T) {
	ctx := context.Background()
	upstream := newUpstream(t)
	s := newStore(t)
	repo := config.Repo{Name: "app", Upstream: upstream}
	require.NoError(t, s.Sync(ctx, repo))
	taskHead, err := s.EnsureBranch(ctx, "app", "atq/1-fix", "main", false)
	require.NoError(t, err)

	// The upstream moves, and it carries a branch with the task prefix.
	newMain := commit(t, upstream, "more.txt", "more\n", "second commit")
	git(t, upstream, "branch", "atq/1-fix")
	git(t, upstream, "branch", "atq/9-foreign")
	git(t, upstream, "tag", "v1")

	require.NoError(t, s.Sync(ctx, repo))
	mainHead, _, err := s.Head(ctx, "app", "main")
	require.NoError(t, err)
	assert.Equal(t, newMain, mainHead)
	kept, _, err := s.Head(ctx, "app", "atq/1-fix")
	require.NoError(t, err)
	assert.Equal(t, taskHead, kept, "the fetch must not move a task branch")
	_, ok, err := s.Head(ctx, "app", "atq/9-foreign")
	require.NoError(t, err)
	assert.False(t, ok, "the fetch must not import a branch with the task prefix")
	assert.Equal(t, newMain, git(t, s.Path("app"), "rev-parse", "v1^{commit}"))
}

func TestSyncWithoutUpstream(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := config.Repo{Name: "local", Base: "main"}
	require.NoError(t, s.Sync(ctx, repo))
	require.NoError(t, s.Sync(ctx, repo), "a second sync of an existing repository is fine")
	assert.True(t, s.Exists("local"))

	_, err := s.EnsureBranch(ctx, "local", "atq/1-x", "main", false)
	require.ErrorContains(t, err, `no branch "main"`)
	require.ErrorContains(t, err, s.Path("local"))
}

func TestErrors(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	err := s.Sync(ctx, config.Repo{Name: "gone", Upstream: filepath.Join(t.TempDir(), "missing")})
	require.ErrorContains(t, err, "repository gone: fetch from")

	_, _, err = s.Head(ctx, "absent", "main")
	require.ErrorContains(t, err, "not in the store")
	_, err = s.EnsureBranch(ctx, "absent", "atq/1", "main", false)
	require.Error(t, err)

	require.NoError(t, s.Sync(ctx, config.Repo{Name: "empty"}))
	_, err = s.Ahead(ctx, "empty", "main", "atq/1")
	require.Error(t, err)
	_, err = s.Review(ctx, "empty", "main", "atq/1")
	require.Error(t, err)
}

func TestOpenNeedsGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := Open(t.TempDir())
	require.ErrorContains(t, err, "git program is not on PATH")
}

func TestOpenNeedsWritableDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	_, err := Open(filepath.Join(file, "git"))
	require.Error(t, err)
}

func TestBranchName(t *testing.T) {
	cases := []struct {
		id    int
		title string
		want  string
	}{
		{1, "Fix the bug", "atq/1-fix-the-bug"},
		{12, "  crash: nil pointer in Parse() !! ", "atq/12-crash-nil-pointer-in-parse"},
		{3, "", "atq/3"},
		{4, "日本語", "atq/4"},
		{5, strings.Repeat("abcdefghij ", 9), "atq/5-abcdefghij-abcdefghij-abcdefghij-abcdefg"},
	}
	for _, c := range cases {
		got := BranchName(c.id, c.title)
		assert.Equal(t, c.want, got)
		_, err := tryGit("", "check-ref-format", "refs/heads/"+got)
		assert.NoError(t, err, "%q must be a valid branch name", got)
	}
}
