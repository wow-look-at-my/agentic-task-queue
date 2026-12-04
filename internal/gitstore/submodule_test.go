package gitstore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
)

func TestResolveURL(t *testing.T) {
	cases := []struct{ remote, url, want string }{
		{"https://github.com/org/app.git", "../lib.git", "https://github.com/org/lib.git"},
		{"https://github.com/org/app.git/", "../lib.git", "https://github.com/org/lib.git"},
		{"https://github.com/org/app", "./sub", "https://github.com/org/app/sub"},
		{"https://github.com/org/app.git", "../../other/lib", "https://github.com/other/lib"},
		{"git@github.com:org/app.git", "../lib.git", "git@github.com:org/lib.git"},
		{"git@github.com:app.git", "../lib.git", "git@github.com:lib.git"},
		{"/srv/git/app", "../lib", "/srv/git/lib"},
		{"https://github.com/org/app.git", "https://example.test/x.git", "https://example.test/x.git"},
	}
	for _, c := range cases {
		got, err := resolveURL(c.remote, c.url)
		require.NoError(t, err, "%s + %s", c.remote, c.url)
		assert.Equal(t, c.want, got, "%s + %s", c.remote, c.url)
	}
	_, err := resolveURL("", "../lib")
	assert.ErrorContains(t, err, "has no upstream")
	_, err = resolveURL("https://github.com/app", "../../../x")
	assert.ErrorContains(t, err, "goes above the remote")
}

func TestURLKeyAndMirrorName(t *testing.T) {
	for _, url := range []string{"https://github.com/Org/Lib.git", "https://user@github.com/org/lib/", "git@github.com:org/lib.git", "ssh://git@github.com/org/lib"} {
		assert.Equal(t, "github.com/org/lib", urlKey(url), url)
	}
	name := mirrorName("https://github.com/org/lib.git")
	assert.True(t, strings.HasPrefix(name, config.MirrorPrefix+"github.com-org-lib-"), name)
	assert.Equal(t, name, mirrorName("git@github.com:org/lib.git"), "the forms of one URL share one mirror")
	assert.NotEqual(t, name, mirrorName("https://github.com/org/lib2.git"))
}

// addSubmodule records a gitlink to sub at path, with the given url in .gitmodules.
func addSubmodule(t *testing.T, dir, path, url, commit string) {
	t.Helper()
	gitmodules := filepath.Join(dir, ".gitmodules")
	old, _ := os.ReadFile(gitmodules)
	entry := "[submodule \"" + path + "\"]\n\tpath = " + path + "\n\turl = " + url + "\n"
	require.NoError(t, os.WriteFile(gitmodules, append(old, entry...), 0o644))
	git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+commit+","+path)
	git(t, dir, "add", ".gitmodules")
	git(t, dir, "commit", "--quiet", "-m", "add submodule "+path)
}

func TestSubmodulesAreFoundAndMirrored(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	// lib is a configured repository. tool is not, so the store mirrors it. deep sits inside tool.
	deep := filepath.Join(parent, "deep")
	tool := filepath.Join(parent, "tool")
	lib := filepath.Join(parent, "lib")
	app := filepath.Join(parent, "app")
	for _, dir := range []string{deep, tool, lib, app} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		git(t, dir, "init", "--quiet", "--initial-branch=main")
		commit(t, dir, "README.md", filepath.Base(dir)+"\n", "first commit")
	}
	addSubmodule(t, tool, "deep", "../deep", git(t, deep, "rev-parse", "HEAD"))
	addSubmodule(t, app, "vendor/lib", "../lib", git(t, lib, "rev-parse", "HEAD"))
	addSubmodule(t, app, "tools/tool", tool, git(t, tool, "rev-parse", "HEAD"))

	s := newStore(t)
	repos := []config.Repo{{Name: "app", Upstream: app}, {Name: "lib", Upstream: lib}}
	for _, r := range repos {
		require.NoError(t, s.Sync(ctx, r))
	}
	_, err := s.EnsureBranch(ctx, "app", "atq/1-x", "main", false)
	require.NoError(t, err)

	subs, err := s.Submodules(ctx, repos, []Root{{Repo: repos[0], Rev: "atq/1-x"}})
	require.NoError(t, err)
	require.Len(t, subs, 3)
	assert.Equal(t, Submodule{URL: lib, Repo: "lib"}, subs[0], "a configured repository serves its own upstream")
	assert.Equal(t, tool, subs[1].URL)
	assert.True(t, strings.HasPrefix(subs[1].Repo, config.MirrorPrefix), subs[1].Repo)
	assert.True(t, s.Exists(subs[1].Repo), "the store mirrors a submodule that no repository serves")
	assert.Equal(t, deep, subs[2].URL, "a submodule inside a submodule resolves against the URL of its parent")
	assert.True(t, s.Exists(subs[2].Repo))

	// A gitlink to a commit that no branch of the submodule holds cannot be checked out.
	work := t.TempDir()
	git(t, work, "clone", "--quiet", lib, ".")
	lost := commit(t, work, "lost.txt", "x\n", "only local")
	addSubmodule(t, app, "lost", "../lib", lost)
	require.NoError(t, s.Sync(ctx, repos[0]))
	_, err = s.Submodules(ctx, repos, []Root{{Repo: repos[0], Rev: "main"}})
	assert.ErrorContains(t, err, "which no branch of")
}
