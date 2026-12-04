// http.go holds Access.

package gitstore

import (
	"fmt"
	"net/http"
	"net/http/cgi"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
)

// Access says what one caller can do with the store.
type Access struct {
	// Read lists the repositories the caller can fetch.
	Read []string
	// PushBranch accepts a push in each repository of PushRepos. Empty means no push at all.
	PushRepos  []string
	PushBranch string
	// Visible lists the task branches the caller sees, besides PushBranch. Every other task branch is hidden.
	Visible []string
	// ShowAll shows every task branch. It is for the person who reviews the work.
	ShowAll bool
}

var repoPath = regexp.MustCompile(`^/([A-Za-z0-9][A-Za-z0-9._-]*)\.git/(.+)$`)

const (
	uploadPack  = "git-upload-pack"
	receivePack = "git-receive-pack"
)

// Handler serves the smart HTTP protocol for paths of the form /<name>.git/....
//
// It refuses the dumb protocol, because a plain file read would show the hidden branches.
func (s *Store) Handler(a Access) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := repoPath.FindStringSubmatch(r.URL.Path)
		if m == nil {
			http.Error(w, "no such repository", http.StatusNotFound)
			return
		}
		name, rest := m[1], m[2]
		canPush := slices.Contains(a.PushRepos, name) && a.PushBranch != ""
		if (!slices.Contains(a.Read, name) && !canPush) || !s.Exists(name) {
			http.Error(w, "no such repository", http.StatusNotFound)
			return
		}
		service := ""
		switch {
		case r.Method == http.MethodGet && rest == "info/refs":
			service = r.URL.Query().Get("service")
		case r.Method == http.MethodPost && (rest == uploadPack || rest == receivePack):
			service = rest
		}
		switch service {
		case uploadPack:
		case receivePack:
			if !canPush {
				http.Error(w, fmt.Sprintf("this caller cannot push to %s", name), http.StatusForbidden)
				return
			}
		default:
			http.Error(w, "only the smart git protocol is served", http.StatusForbidden)
			return
		}
		if !a.ShowAll {
			// With this header git serves a hidden commit to a client that asks for it by id.
			r = r.Clone(r.Context())
			r.Header.Del("Git-Protocol")
		}
		backend := &cgi.Handler{
			Path: s.git,
			Args: []string{"http-backend"},
			Dir:  s.dir,
			Env:  s.backendEnv(a, canPush),
		}
		backend.ServeHTTP(w, r)
	})
}

// backendEnv builds the environment of one git http-backend call. The git settings travel in the environment, so they apply to this call only.
func (s *Store) backendEnv(a Access, canPush bool) []string {
	settings := [][2]string{
		{"http.uploadpack", "true"},
		{"http.receivepack", strconv.FormatBool(canPush)},
		{"uploadpack.allowTipSHA1InWant", "false"},
		{"uploadpack.allowReachableSHA1InWant", "false"},
		{"uploadpack.allowAnySHA1InWant", "false"},
		{"core.hooksPath", s.hooks},
		{"receive.denyDeletes", "true"},
	}
	if !a.ShowAll {
		settings = append(settings, [2]string{"transfer.hideRefs", "refs/heads/" + strings.TrimSuffix(config.BranchPrefix, "/")})
		shown := a.Visible
		if a.PushBranch != "" {
			shown = append(slices.Clone(shown), a.PushBranch)
		}
		for _, branch := range shown {
			settings = append(settings, [2]string{"transfer.hideRefs", "!refs/heads/" + branch})
		}
	}
	env := []string{
		"GIT_PROJECT_ROOT=" + s.dir,
		"GIT_HTTP_EXPORT_ALL=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=" + strconv.Itoa(len(settings)),
	}
	for i, kv := range settings {
		env = append(env,
			"GIT_CONFIG_KEY_"+strconv.Itoa(i)+"="+kv[0],
			"GIT_CONFIG_VALUE_"+strconv.Itoa(i)+"="+kv[1],
		)
	}
	if canPush {
		env = append(env, "ATQ_PUSH_REF=refs/heads/"+a.PushBranch)
	}
	return env
}
