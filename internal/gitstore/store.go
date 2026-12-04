// Package gitstore keeps the bare repositories that hold all agent work.
//
// A sandbox reaches a repository only through Handler, which shows one task its own branch and accepts a push to that branch alone.
package gitstore

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
)

//go:embed pre-receive.sh
var preReceive []byte

// Store is a directory of bare repositories.
type Store struct {
	dir   string
	hooks string
	git   string
}

// Open prepares the store directory and the push hook.
func Open(dir string) (*Store, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git store: the git program is not on PATH: %w", err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("git store: %w", err)
	}
	hooks := filepath.Join(abs, ".hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		return nil, fmt.Errorf("git store: %w", err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-receive"), preReceive, 0o755); err != nil {
		return nil, fmt.Errorf("git store: write the push hook: %w", err)
	}
	return &Store{dir: abs, hooks: hooks, git: git}, nil
}

// Path returns the directory of a repository.
func (s *Store) Path(name string) string {
	return filepath.Join(s.dir, name+".git")
}

// Exists reports whether the store holds a repository.
func (s *Store) Exists(name string) bool {
	_, err := os.Stat(filepath.Join(s.Path(name), "HEAD"))
	return err == nil
}

// run executes git. hostConfig keeps the git configuration of the user, which a fetch from upstream needs for its credentials.
func (s *Store) run(ctx context.Context, hostConfig bool, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.git, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if !hostConfig {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Sync makes the repository when it is missing, and fetches the branches and tags of its upstream.
//
// The fetch never touches a task branch.
func (s *Store) Sync(ctx context.Context, repo config.Repo) error {
	path := s.Path(repo.Name)
	if !s.Exists(repo.Name) {
		if _, err := s.run(ctx, false, s.dir, "init", "--quiet", "--bare", path); err != nil {
			return fmt.Errorf("repository %s: %w", repo.Name, err)
		}
	}
	if repo.Upstream == "" {
		return nil
	}
	_, err := s.run(ctx, true, path, "fetch", "--quiet", repo.Upstream,
		"+refs/heads/*:refs/heads/*",
		"+refs/tags/*:refs/tags/*",
		"^refs/heads/"+config.BranchPrefix+"*",
	)
	if err != nil {
		return fmt.Errorf("repository %s: fetch from %s: %w", repo.Name, repo.Upstream, err)
	}
	out, err := s.run(ctx, true, path, "ls-remote", "--symref", repo.Upstream, "HEAD")
	if err != nil {
		return fmt.Errorf("repository %s: read the default branch of %s: %w", repo.Name, repo.Upstream, err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		ref, ok := strings.CutPrefix(line, "ref: ")
		if !ok {
			continue
		}
		ref, _, _ = strings.Cut(ref, "\t")
		if _, err := s.run(ctx, false, path, "symbolic-ref", "HEAD", ref); err != nil {
			return fmt.Errorf("repository %s: %w", repo.Name, err)
		}
	}
	return nil
}

// BaseBranch returns the branch a task starts from: the configured base, or the default branch of the repository.
func (s *Store) BaseBranch(ctx context.Context, repo config.Repo) (string, error) {
	if repo.Base != "" {
		return repo.Base, nil
	}
	out, err := s.run(ctx, false, s.Path(repo.Name), "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("repository %s: no default branch: %w", repo.Name, err)
	}
	return out, nil
}

// Head returns the commit of a branch. ok is false when the branch does not exist.
func (s *Store) Head(ctx context.Context, name, branch string) (sha string, ok bool, err error) {
	if !s.Exists(name) {
		return "", false, fmt.Errorf("repository %s is not in the store", name)
	}
	out, err := s.run(ctx, false, s.Path(name), "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", false, nil
		}
		return "", false, err
	}
	return out, true, nil
}

// EnsureBranch makes a task branch at the base when it is missing. With reset it moves an existing branch back to the base.
func (s *Store) EnsureBranch(ctx context.Context, name, branch, base string, reset bool) (string, error) {
	baseSHA, ok, err := s.Head(ctx, name, base)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("repository %s has no branch %q to start from; push one to %s", name, base, s.Path(name))
	}
	if !reset {
		head, exists, err := s.Head(ctx, name, branch)
		if err != nil {
			return "", err
		}
		if exists {
			return head, nil
		}
	}
	if _, err := s.run(ctx, false, s.Path(name), "update-ref", "refs/heads/"+branch, baseSHA); err != nil {
		return "", fmt.Errorf("repository %s: make branch %s: %w", name, branch, err)
	}
	return baseSHA, nil
}

// Ahead counts the commits a branch has over a base.
func (s *Store) Ahead(ctx context.Context, name, base, branch string) (int, error) {
	out, err := s.run(ctx, false, s.Path(name), "rev-list", "--count", "refs/heads/"+base+"..refs/heads/"+branch)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// Review returns the commit subjects and the size of the change a branch has over a base.
func (s *Store) Review(ctx context.Context, name, base, branch string) (string, error) {
	log, err := s.run(ctx, false, s.Path(name), "log", "--format=%h %s", "refs/heads/"+base+"..refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	stat, err := s.run(ctx, false, s.Path(name), "diff", "--shortstat", "refs/heads/"+base+"...refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(log + "\n" + stat), nil
}

// Diff returns the patch a task branch adds to its base.
func (s *Store) Diff(ctx context.Context, name, base, branch string) (string, error) {
	return s.run(ctx, false, s.Path(name), "diff", "--no-color", "--no-ext-diff", "refs/heads/"+base+"...refs/heads/"+branch)
}

// BranchName makes the branch name of a task from its id and its title.
func BranchName(id int, title string) string {
	var slug strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		if slug.Len() >= 40 {
			break
		}
		isWord := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if !isWord {
			dash = slug.Len() > 0
			continue
		}
		if dash {
			slug.WriteByte('-')
			dash = false
		}
		slug.WriteRune(r)
	}
	name := config.BranchPrefix + strconv.Itoa(id)
	if slug.Len() == 0 {
		return name
	}
	return name + "-" + slug.String()
}
