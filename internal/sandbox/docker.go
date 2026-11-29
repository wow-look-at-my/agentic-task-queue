// Package sandbox runs one container for one task run, and removes it afterwards.
package sandbox

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

//go:embed entry.sh
var entry string

const (
	// shimPath is where the daemon puts its own binary in each container.
	shimPath = "/atq-shim"
	// DefaultLabel marks the containers of the daemon.
	DefaultLabel = "atq.managed=1"
)

// Container describes one sandbox.
type Container struct {
	Name     string
	Image    string
	Platform string
	// Args are more arguments for docker create.
	Args []string
}

// Box runs sandboxes.
type Box interface {
	// Run starts a sandbox and returns its exit code when it ends. serve gets the output and the input of the container.
	Run(ctx context.Context, c Container, serve func(fromBox io.ReadCloser, toBox io.WriteCloser), logs func(line string)) (int, error)
	// Cleanup removes the sandboxes that an earlier daemon left behind.
	Cleanup(ctx context.Context) error
}

// Docker is the Box that uses the docker client program.
type Docker struct {
	// Bin is the docker client program.
	Bin string
	// ShimBinary is the host path of the program that runs inside each container.
	ShimBinary string
	// Label marks each container, and Cleanup removes every container that has it. Empty means DefaultLabel.
	Label string
}

func (d *Docker) label() string {
	if d.Label == "" {
		return DefaultLabel
	}
	return d.Label
}

func (d *Docker) docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", d.Bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// remove deletes a container and its volumes. It runs after the context of the task has ended, so it has its own.
func (d *Docker) remove(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err := d.docker(ctx, "rm", "--force", "--volumes", name)
	return err
}

// Run makes the container with no network, copies the shim into it, and attaches to its stdio.
func (d *Docker) Run(ctx context.Context, c Container, serve func(io.ReadCloser, io.WriteCloser), logs func(string)) (code int, err error) {
	args := []string{"create", "--name", c.Name, "--label", d.label(), "--network", "none", "--interactive"}
	if c.Platform != "" {
		args = append(args, "--platform", c.Platform)
	}
	args = append(args, c.Args...)
	args = append(args, "--entrypoint", "/bin/sh", c.Image, "-c", entry)
	if _, err := d.docker(ctx, args...); err != nil {
		return 0, err
	}
	defer func() {
		if rmErr := d.remove(c.Name); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("the sandbox %s is still there: %w", c.Name, rmErr))
		}
	}()
	if _, err := d.docker(ctx, "cp", d.ShimBinary, c.Name+":"+shimPath); err != nil {
		return 0, err
	}

	cmd := exec.Command(d.Bin, "start", "--attach", "--interactive", c.Name)
	toBox, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	fromBox, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	errStream, err := cmd.StderrPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("%s start: %w", d.Bin, err)
	}
	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		serve(fromBox, toBox)
	}()
	go func() {
		defer readers.Done()
		scanLines(errStream, logs)
	}()
	ended := make(chan struct{})
	go func() {
		readers.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), time.Minute)
		if _, killErr := d.docker(stop, "kill", c.Name); killErr != nil {
			logs("atq: " + killErr.Error())
		}
		cancel()
		<-ended
	}
	// Wait closes the pipes, so it runs after both readers have seen the end.
	waitErr := cmd.Wait()
	var exit *exec.ExitError
	switch {
	case waitErr == nil:
		return 0, nil
	case errors.As(waitErr, &exit):
		return exit.ExitCode(), nil
	}
	return 0, waitErr
}

// scanLines calls fn for each line. A line of any length is fine.
func scanLines(r io.Reader, fn func(string)) {
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadString('\n')
		if line = strings.TrimRight(line, "\r\n"); line != "" {
			fn(line)
		}
		if err != nil {
			return
		}
	}
}

// Cleanup removes every container that carries the label.
func (d *Docker) Cleanup(ctx context.Context) error {
	out, err := d.docker(ctx, "ps", "--all", "--quiet", "--filter", "label="+d.label())
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range strings.Fields(out) {
		errs = append(errs, d.remove(id))
	}
	return errors.Join(errs...)
}
