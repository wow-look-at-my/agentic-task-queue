// Package shim runs inside the sandbox. It joins the container to the gateway, prepares the checkout, runs the agent, and saves the work the agent left behind.
package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wow-look-at-my/agentic-task-queue/internal/gateway"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// session holds what the shim needs after it has reached the gateway.
type session struct {
	// base is the URL of the gateway inside the sandbox.
	base string
	http *http.Client
	out  io.Writer
	home string
	self string
	// env is the environment of every child process.
	env []string
}

func newClient() *http.Client {
	// The proxy variables of the sandbox point at the gateway itself, so the shim must not read them.
	return &http.Client{Transport: &http.Transport{Proxy: nil}}
}

// call sends one request to the gateway. It decodes a JSON answer into out when out is not nil.
func call(ctx context.Context, client *http.Client, method, url string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("gateway: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, fmt.Errorf("gateway: %w", err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return resp.StatusCode, fmt.Errorf("gateway: %s %s: %s: %s", method, url, resp.Status, strings.TrimSpace(string(raw)))
	}
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("gateway: %s %s: %w", method, url, err)
		}
	}
	return resp.StatusCode, nil
}

// note adds a line to the transcript. When the gateway is gone the line goes to the output of the container.
func (s *session) note(ctx context.Context, kind, text string) {
	if _, err := call(ctx, s.http, http.MethodPost, s.base+"/note", gateway.Note{Kind: kind, Text: text}, nil); err != nil {
		fmt.Fprintf(s.out, "atq shim: %s (the note did not reach the gateway: %v)\n", text, err)
	}
}

// declared reports whether the agent has made its declaration.
func (s *session) declared(ctx context.Context) (bool, error) {
	status, err := call(ctx, s.http, http.MethodGet, s.base+"/outcome", nil, nil)
	return status == http.StatusOK, err
}

// Declare sends the declaration of the agent. The task-done and task-giveup commands call it.
func Declare(ctx context.Context, gatewayURL, status, summary string) error {
	if gatewayURL == "" {
		return errors.New("ATQ_GATEWAY is not set; this command works only inside a task sandbox")
	}
	_, err := call(ctx, newClient(), http.MethodPost, gatewayURL+"/outcome", gateway.Outcome{Status: status, Summary: summary}, nil)
	return err
}

// run executes one program and returns its combined output.
func (s *session) run(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = s.env
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, text)
	}
	return text, nil
}

func (s *session) git(ctx context.Context, dir string, args ...string) (string, error) {
	return s.run(ctx, dir, "git", args...)
}

// salvage commits and pushes what the agent left behind. It only adds commits, so it cannot remove work that is already in the store.
func (s *session) salvage(ctx context.Context, repoDir, branch string) (bool, error) {
	if _, err := os.Stat(repoDir); err != nil {
		return false, nil
	}
	salvaged := false
	if _, err := s.git(ctx, repoDir, "add", "-A"); err != nil {
		return false, err
	}
	dirty, err := s.git(ctx, repoDir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	if dirty != "" {
		if _, err := s.git(ctx, repoDir, "commit", "--quiet", "--no-verify", "-m", "WIP: work the agent left uncommitted"); err != nil {
			return false, err
		}
		salvaged = true
		s.note(ctx, transcript.KindSystem, "the shim committed work the agent left uncommitted in "+filepath.Base(repoDir))
	}
	local, err := s.git(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil {
		return salvaged, err
	}
	remote, err := s.git(ctx, repoDir, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return salvaged, err
	}
	stored, _, _ := strings.Cut(remote, "\t")
	if stored == local {
		return salvaged, nil
	}
	if stored != "" {
		// The store is ahead of the checkout when the agent pushed and then moved to an older commit.
		if _, err := s.git(ctx, repoDir, "merge-base", "--is-ancestor", "HEAD", stored); err == nil {
			return salvaged, nil
		}
	}
	if _, err := s.git(ctx, repoDir, "push", "--quiet", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return salvaged, fmt.Errorf("the work in the sandbox is not in the store: %w", err)
	}
	s.note(ctx, transcript.KindSystem, "the shim pushed commits the agent left unpushed in "+filepath.Base(repoDir))
	return true, nil
}
