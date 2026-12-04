package gitstore

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
)

// fixture is a store with the repositories app and lib. Task one has a secret commit on its branch.
type fixture struct {
	store      *Store
	secretHead string
	mainHead   string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)
	require.NoError(t, s.Sync(ctx, config.Repo{Name: "app", Upstream: newUpstream(t)}))
	require.NoError(t, s.Sync(ctx, config.Repo{Name: "lib", Upstream: newUpstream(t)}))
	mainHead, err := s.EnsureBranch(ctx, "app", "atq/1-secret", "main", false)
	require.NoError(t, err)
	_, err = s.EnsureBranch(ctx, "app", "atq/2-mine", "main", false)
	require.NoError(t, err)

	work := t.TempDir()
	git(t, work, "clone", "--quiet", s.Path("app"), ".")
	git(t, work, "checkout", "--quiet", "atq/1-secret")
	secret := commit(t, work, "secret.txt", "the work of another task\n", "secret work")
	git(t, work, "push", "--quiet", "origin", "atq/1-secret")
	return fixture{store: s, secretHead: secret, mainHead: mainHead}
}

func serve(t *testing.T, s *Store, a Access) string {
	t.Helper()
	srv := httptest.NewServer(s.Handler(a))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestTaskSeesAndPushesOnlyItsBranch(t *testing.T) {
	for _, version := range []string{"0", "2"} {
		t.Run("protocol "+version, func(t *testing.T) {
			f := newFixture(t)
			url := serve(t, f.store, Access{Read: []string{"app"}, PushRepos: []string{"app"}, PushBranch: "atq/2-mine"})
			proto := "protocol.version=" + version

			refs := git(t, "", "-c", proto, "ls-remote", url+"/app.git")
			assert.Contains(t, refs, "refs/heads/main")
			assert.Contains(t, refs, "refs/heads/atq/2-mine")
			assert.NotContains(t, refs, "atq/1-secret", "the branch of another task must be hidden")
			assert.NotContains(t, refs, f.secretHead)

			work := t.TempDir()
			git(t, work, "-c", proto, "clone", "--quiet", "--branch", "atq/2-mine", url+"/app.git", ".")
			out, err := tryGit(work, "-c", proto, "fetch", "origin", f.secretHead)
			require.Error(t, err, "a hidden commit must not be fetched by its id: %s", out)
			out, err = tryGit(work, "-c", proto, "fetch", "origin", "refs/heads/atq/1-secret")
			require.Error(t, err, "a hidden branch must not be fetched by its name: %s", out)

			mine := commit(t, work, "fix.txt", "fixed\n", "my fix")
			git(t, work, "-c", proto, "push", "--quiet", "origin", "HEAD:atq/2-mine")
			head, _, err := f.store.Head(context.Background(), "app", "atq/2-mine")
			require.NoError(t, err)
			assert.Equal(t, mine, head)

			for _, target := range []string{"HEAD:main", "HEAD:atq/1-secret", "HEAD:atq/3-new", "HEAD:refs/tags/v9", ":atq/2-mine"} {
				out, err := tryGit(work, "-c", proto, "push", "origin", target)
				require.Error(t, err, "push %s must be refused: %s", target, out)
			}
			main, _, err := f.store.Head(context.Background(), "app", "main")
			require.NoError(t, err)
			assert.Equal(t, f.mainHead, main, "main must not move")
			secret, _, err := f.store.Head(context.Background(), "app", "atq/1-secret")
			require.NoError(t, err)
			assert.Equal(t, f.secretHead, secret)
			_, ok, err := f.store.Head(context.Background(), "app", "atq/3-new")
			require.NoError(t, err)
			assert.False(t, ok)

			// A rewrite of its own branch is allowed.
			git(t, work, "commit", "--quiet", "--amend", "-m", "my better fix")
			git(t, work, "-c", proto, "push", "--quiet", "--force", "origin", "HEAD:atq/2-mine")
			amended, _, err := f.store.Head(context.Background(), "app", "atq/2-mine")
			require.NoError(t, err)
			assert.Equal(t, git(t, work, "rev-parse", "HEAD"), amended)
		})
	}
}

func TestTaskPushesItsBranchInEachRepository(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, err := f.store.EnsureBranch(ctx, "lib", "atq/2-mine", "main", false)
	require.NoError(t, err)
	url := serve(t, f.store, Access{Read: []string{"app", "lib"}, PushRepos: []string{"app", "lib"}, PushBranch: "atq/2-mine"})

	for _, name := range []string{"app", "lib"} {
		work := t.TempDir()
		git(t, work, "clone", "--quiet", "--branch", "atq/2-mine", url+"/"+name+".git", ".")
		mine := commit(t, work, "fix.txt", "fixed in "+name+"\n", "fix "+name)
		git(t, work, "push", "--quiet", "origin", "HEAD:atq/2-mine")
		head, _, err := f.store.Head(ctx, name, "atq/2-mine")
		require.NoError(t, err)
		assert.Equal(t, mine, head, "the task branch of %s takes the push", name)
		out, err := tryGit(work, "push", "origin", "HEAD:main")
		require.Error(t, err, "main of %s must refuse the push: %s", name, out)
	}
}

func TestPushRefusalNamesTheReason(t *testing.T) {
	f := newFixture(t)
	url := serve(t, f.store, Access{Read: []string{"app"}, PushRepos: []string{"app"}, PushBranch: "atq/2-mine"})
	work := t.TempDir()
	git(t, work, "clone", "--quiet", "--branch", "atq/2-mine", url+"/app.git", ".")
	commit(t, work, "fix.txt", "fixed\n", "my fix")
	out, err := tryGit(work, "push", "origin", "HEAD:atq/3-new")
	require.Error(t, err)
	assert.Contains(t, out, "this task can push only to refs/heads/atq/2-mine")
}

func TestReadOnlyAccess(t *testing.T) {
	f := newFixture(t)
	url := serve(t, f.store, Access{Read: []string{"lib"}})

	work := t.TempDir()
	git(t, work, "clone", "--quiet", url+"/lib.git", ".")
	commit(t, work, "x.txt", "x\n", "x")
	out, err := tryGit(work, "push", "origin", "HEAD:main")
	require.Error(t, err, "a read-only repository must refuse a push: %s", out)

	out, err = tryGit(t.TempDir(), "clone", "--quiet", url+"/app.git", ".")
	require.Error(t, err, "a repository outside the read list must not be served: %s", out)
}

func TestVisibleAndShowAll(t *testing.T) {
	f := newFixture(t)

	follow := serve(t, f.store, Access{Read: []string{"app"}, PushRepos: []string{"app"}, PushBranch: "atq/2-mine", Visible: []string{"atq/1-secret"}})
	refs := git(t, "", "ls-remote", follow+"/app.git")
	assert.Contains(t, refs, "refs/heads/atq/1-secret", "a branch the task follows is shown")
	assert.Contains(t, refs, "refs/heads/atq/2-mine")

	review := serve(t, f.store, Access{Read: []string{"app"}, ShowAll: true})
	refs = git(t, "", "ls-remote", review+"/app.git")
	assert.Contains(t, refs, "refs/heads/atq/1-secret")
	assert.Contains(t, refs, "refs/heads/atq/2-mine")
	out, err := tryGit(t.TempDir(), "clone", "--quiet", "--branch", "atq/1-secret", review+"/app.git", ".")
	require.NoError(t, err, out)
}

func TestOnlyTheSmartProtocolIsServed(t *testing.T) {
	f := newFixture(t)
	url := serve(t, f.store, Access{Read: []string{"app"}, PushRepos: []string{"app"}, PushBranch: "atq/2-mine"})

	cases := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/app.git/HEAD", http.StatusForbidden},
		{http.MethodGet, "/app.git/packed-refs", http.StatusForbidden},
		{http.MethodGet, "/app.git/objects/info/packs", http.StatusForbidden},
		{http.MethodGet, "/app.git/refs/heads/atq/1-secret", http.StatusForbidden},
		{http.MethodGet, "/app.git/info/refs", http.StatusForbidden},
		{http.MethodGet, "/app.git/info/refs?service=git-upload-archive", http.StatusForbidden},
		{http.MethodPost, "/app.git/git-upload-archive", http.StatusForbidden},
		{http.MethodGet, "/app.git/git-upload-pack", http.StatusForbidden},
		{http.MethodGet, "/missing.git/info/refs?service=git-upload-pack", http.StatusNotFound},
		{http.MethodGet, "/lib.git/info/refs?service=git-upload-pack", http.StatusNotFound},
		{http.MethodGet, "/../app.git/info/refs?service=git-upload-pack", http.StatusNotFound},
		{http.MethodGet, "/app/info/refs?service=git-upload-pack", http.StatusNotFound},
		{http.MethodGet, "/", http.StatusNotFound},
	}
	for _, c := range cases {
		req, err := http.NewRequest(c.method, url+c.path, nil)
		require.NoError(t, err)
		resp, err := http.DefaultTransport.RoundTrip(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		assert.Equal(t, c.want, resp.StatusCode, "%s %s", c.method, c.path)
	}

	readOnly := serve(t, f.store, Access{Read: []string{"app"}})
	resp, err := http.Get(readOnly + "/app.git/info/refs?service=git-receive-pack")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}
