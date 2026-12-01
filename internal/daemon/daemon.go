// Package daemon joins the parts into the running service: the queue loop, the source pollers and the HTTP interface.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/wow-look-at-my/agentic-task-queue/internal/api"
	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gitstore"
	"github.com/wow-look-at-my/agentic-task-queue/internal/queue"
	"github.com/wow-look-at-my/agentic-task-queue/internal/runner"
	"github.com/wow-look-at-my/agentic-task-queue/internal/sandbox"
	"github.com/wow-look-at-my/agentic-task-queue/internal/source"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// Options configures one daemon.
type Options struct {
	Config *config.Config
	// Box replaces the docker driver. Nil means docker.
	Box sandbox.Box
	// Ready hears the address of the HTTP interface when it accepts connections.
	Ready func(addr string)
}

// Run serves until ctx ends. It then lets the current sandbox save its work before it returns.
func Run(ctx context.Context, o Options) error {
	cfg := o.Config
	store, err := queue.Open(filepath.Join(cfg.StateDir, "queue.json"))
	if err != nil {
		return err
	}
	repos, err := gitstore.Open(filepath.Join(cfg.StateDir, "git"))
	if err != nil {
		return err
	}
	box := o.Box
	if box == nil {
		shim, err := shimBinary(cfg)
		if err != nil {
			return err
		}
		// The label names the state directory, so a daemon removes only the sandboxes of its own state.
		box = &sandbox.Docker{Bin: cfg.Sandbox.Docker, ShimBinary: shim, Label: "atq.state=" + cfg.StateDir}
	}
	logs := transcript.NewRegistry(filepath.Join(cfg.StateDir, "tasks"))
	loop := &runner.Runner{Cfg: cfg, Store: store, Git: repos, Box: box, Logs: logs}
	server := &api.Server{Cfg: cfg, Store: store, Loop: loop, Logs: logs, Git: repos}
	for _, src := range cfg.Sources {
		server.Sources = append(server.Sources, &source.Poller{Source: src, Cfg: cfg, Store: store})
	}

	ln, err := net.Listen("tcp", cfg.API.Listen)
	if err != nil {
		return fmt.Errorf("cannot listen on %s: %w", cfg.API.Listen, err)
	}
	httpServer := &http.Server{Handler: server.Handler()}
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(ln) }()
	slog.Info("the daemon is up", "http", "http://"+ln.Addr().String(), "state", cfg.StateDir)
	if o.Ready != nil {
		o.Ready(ln.Addr().String())
	}

	var background sync.WaitGroup
	background.Go(func() { loop.Loop(ctx) })
	for _, poller := range server.Sources {
		background.Go(func() { poller.Loop(ctx) })
	}

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		return fmt.Errorf("the HTTP interface stopped: %w", err)
	}
	slog.Info("the daemon stops; the current sandbox saves its work first")
	background.Wait()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdown); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// shimBinary returns the program the daemon copies into each sandbox. The path names the file itself, because docker cp copies a symlink as a link.
func shimBinary(cfg *config.Config) (string, error) {
	if cfg.Sandbox.ShimBinary != "" {
		resolved, err := filepath.EvalSymlinks(cfg.Sandbox.ShimBinary)
		if err != nil {
			return "", fmt.Errorf("<sandbox shim-binary>: %w", err)
		}
		return resolved, nil
	}
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("cannot find the daemon binary to copy into sandboxes; set <sandbox shim-binary>: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(self)
	if err != nil {
		return "", fmt.Errorf("cannot find the daemon binary to copy into sandboxes; set <sandbox shim-binary>: %w", err)
	}
	return resolved, nil
}
