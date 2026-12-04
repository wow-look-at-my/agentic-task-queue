// submodule.go holds Submodules.

package gitstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/go-containers/set"
)

// Root is a checkout whose submodules a sandbox needs.
type Root struct {
	Repo config.Repo
	// Rev is the branch the sandbox checks out.
	Rev string
}

// Submodule is one repository that a submodule of the workspace names.
type Submodule struct {
	// URL is the address git in the sandbox resolves for the submodule. A rewrite rule leads it to Repo.
	URL string
	// Repo is the store repository that serves URL: a configured repository, or a mirror the store made.
	Repo string
}

// Submodules finds every submodule of the roots, also the submodules inside submodules. It makes and syncs a mirror for each URL that no configured repository has as its upstream.
func (s *Store) Submodules(ctx context.Context, repos []config.Repo, roots []Root) ([]Submodule, error) {
	known := map[string]string{}
	for _, r := range repos {
		if r.Upstream != "" {
			known[urlKey(r.Upstream)] = r.Name
		}
	}
	type item struct{ name, remote, rev string }
	var queue []item
	for _, root := range roots {
		queue = append(queue, item{root.Repo.Name, root.Repo.Upstream, "refs/heads/" + root.Rev})
	}
	seen := set.New[string]()
	synced := set.New[string]()
	var out []Submodule
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		if seen.Contains(it.name + " " + it.rev) {
			continue
		}
		seen.Add(it.name + " " + it.rev)
		modules, err := s.gitmodules(ctx, it.name, it.rev)
		if err != nil {
			return nil, err
		}
		for _, m := range modules {
			url, err := resolveURL(it.remote, m.url)
			if err != nil {
				return nil, fmt.Errorf("repository %s: submodule %s: %w", it.name, m.name, err)
			}
			name, ok := known[urlKey(url)]
			if !ok {
				name = mirrorName(url)
				if !synced.Contains(name) {
					if err := s.Sync(ctx, config.Repo{Name: name, Upstream: url}); err != nil {
						return nil, fmt.Errorf("repository %s: submodule %s: %w", it.name, m.name, err)
					}
					synced.Add(name)
				}
			}
			if !containsURL(out, url) {
				out = append(out, Submodule{URL: url, Repo: name})
			}
			commit, err := s.gitlink(ctx, it.name, it.rev, m.path)
			if err != nil || commit == "" {
				return nil, err
			}
			if _, err := s.run(ctx, false, s.Path(name), "cat-file", "-e", commit+"^{commit}"); err != nil {
				return nil, fmt.Errorf("repository %s: submodule %s points at %s, which no branch of %s holds", it.name, m.name, commit, url)
			}
			queue = append(queue, item{name, url, commit})
		}
	}
	return out, nil
}

type module struct{ name, path, url string }

// gitmodules reads the .gitmodules file of one commit. A commit with no such file has no submodules.
func (s *Store) gitmodules(ctx context.Context, name, rev string) ([]module, error) {
	if _, err := s.run(ctx, false, s.Path(name), "cat-file", "-e", rev+":.gitmodules"); err != nil {
		return nil, nil
	}
	out, err := s.run(ctx, false, s.Path(name), "config", "--blob", rev+":.gitmodules", "--get-regexp", `^submodule\..*\.(path|url)$`)
	if err != nil {
		return nil, fmt.Errorf("repository %s: read .gitmodules of %s: %w", name, rev, err)
	}
	byName := map[string]*module{}
	var order []string
	for line := range strings.SplitSeq(out, "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		key = strings.TrimPrefix(key, "submodule.")
		dot := strings.LastIndex(key, ".")
		sub, field := key[:dot], key[dot+1:]
		m := byName[sub]
		if m == nil {
			m = &module{name: sub}
			byName[sub] = m
			order = append(order, sub)
		}
		if field == "path" {
			m.path = value
		} else {
			m.url = value
		}
	}
	var modules []module
	for _, sub := range order {
		m := byName[sub]
		if m.path == "" || m.url == "" {
			return nil, fmt.Errorf("repository %s: .gitmodules of %s gives submodule %s no path or no url", name, rev, sub)
		}
		modules = append(modules, *m)
	}
	return modules, nil
}

// gitlink returns the commit a submodule path points at. It is empty when the tree has no submodule there.
func (s *Store) gitlink(ctx context.Context, name, rev, path string) (string, error) {
	out, err := s.run(ctx, false, s.Path(name), "ls-tree", rev, "--", path)
	if err != nil {
		return "", fmt.Errorf("repository %s: read the tree of %s: %w", name, rev, err)
	}
	fields := strings.Fields(out)
	if len(fields) < 3 || fields[1] != "commit" {
		return "", nil
	}
	return fields[2], nil
}

func containsURL(list []Submodule, url string) bool {
	for _, m := range list {
		if m.URL == url {
			return true
		}
	}
	return false
}

// resolveURL makes a submodule URL absolute the way git does it: a URL that starts with ./ or ../ is relative to the remote of the repository. That repository holds it.
func resolveURL(remote, url string) (string, error) {
	if !strings.HasPrefix(url, "./") && !strings.HasPrefix(url, "../") {
		return url, nil
	}
	if remote == "" {
		return "", fmt.Errorf("the relative url %q needs a remote, and the repository has no upstream", url)
	}
	base := strings.TrimSuffix(remote, "/")
	for {
		switch {
		case strings.HasPrefix(url, "./"):
			url = url[2:]
		case strings.HasPrefix(url, "../"):
			url = url[3:]
			cut := strings.LastIndexAny(base, "/:")
			if cut < 0 {
				return "", fmt.Errorf("the relative url goes above the remote %q", remote)
			}
			// A scheme separator such as https:// is not a directory to remove.
			if strings.HasSuffix(base[:cut+1], "://") {
				return "", fmt.Errorf("the relative url goes above the remote %q", remote)
			}
			if base[cut] == ':' {
				// In host:path form the colon stays: git@host:app.git and ../lib.git give git@host:lib.git.
				base = base[:cut+1]
			} else {
				base = base[:cut]
			}
		default:
			if strings.HasSuffix(base, ":") {
				return base + url, nil
			}
			return base + "/" + url, nil
		}
	}
}

var (
	scpURL  = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)
	nonName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// urlKey makes the URLs of one repository compare equal: the scheme, the user, a trailing slash and the .git end are dropped.
func urlKey(url string) string {
	key := strings.TrimSuffix(strings.TrimSuffix(url, "/"), ".git")
	if scheme, rest, ok := strings.Cut(key, "://"); ok && !strings.Contains(scheme, "/") {
		key = rest
		if at := strings.Index(key, "@"); at >= 0 && at < strings.Index(key+"/", "/") {
			key = key[at+1:]
		}
	} else if m := scpURL.FindStringSubmatch(key); m != nil && !strings.HasPrefix(key, "/") {
		key = m[1] + "/" + m[2]
	}
	return strings.ToLower(key)
}

// mirrorName makes the store name for a submodule URL that no configured repository serves.
func mirrorName(url string) string {
	key := urlKey(url)
	sum := sha256.Sum256([]byte(key))
	readable := strings.Trim(nonName.ReplaceAllString(key, "-"), "-._")
	if len(readable) > 60 {
		readable = readable[len(readable)-60:]
	}
	return config.MirrorPrefix + readable + "-" + hex.EncodeToString(sum[:4])
}
