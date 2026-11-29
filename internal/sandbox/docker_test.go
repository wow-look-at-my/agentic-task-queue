package sandbox

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run real containers. They need a docker daemon and the image below.
const testImage = "alpine:3.20"

func newDocker(t *testing.T) *Docker {
	t.Helper()
	shim, err := filepath.Abs("testdata/fake-shim.sh")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(shim, 0o755))
	// A label of its own keeps Cleanup away from the containers of other test packages.
	return &Docker{Bin: "docker", ShimBinary: shim, Label: fmt.Sprintf("atq.test=%d", os.Getpid())}
}

func name(t *testing.T) string {
	return fmt.Sprintf("atq-test-%d-%d", os.Getpid(), time.Now().UnixNano())
}

func exists(container string) bool {
	return exec.Command("docker", "inspect", container).Run() == nil
}

type lines struct {
	mu  sync.Mutex
	all []string
}

func (l *lines) add(line string) {
	l.mu.Lock()
	l.all = append(l.all, line)
	l.mu.Unlock()
}

func (l *lines) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.all, "\n")
}

func TestRunHasNoNetworkAndIsRemoved(t *testing.T) {
	d := newDocker(t)
	container := name(t)
	var logs lines
	var answer string
	code, err := d.Run(context.Background(),
		Container{Name: container, Image: testImage, Args: []string{"--env", "ATQ_TEST=from-args"}},
		func(fromBox io.ReadCloser, toBox io.WriteCloser) {
			reader := bufio.NewReader(fromBox)
			_, _ = io.WriteString(toBox, "hello\n")
			answer, _ = reader.ReadString('\n')
			_, _ = io.WriteString(toBox, "exit 7\n")
			_, _ = io.Copy(io.Discard, reader)
		},
		logs.add)
	require.NoError(t, err)
	assert.Equal(t, 7, code, "the exit code of the container comes back")
	assert.Equal(t, "echo: hello\n", answer, "the stdio of the container reaches the caller")
	assert.Contains(t, logs.text(), "interfaces: lo \n", "the sandbox has only the loopback interface")
	assert.Contains(t, logs.text(), "network: none")
	assert.Contains(t, logs.text(), "env: from-args")
	assert.False(t, exists(container), "the container is removed after the run")
}

func TestRunIsKilledWhenTheContextEnds(t *testing.T) {
	d := newDocker(t)
	container := name(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs lines
	started := time.Now()
	code, err := d.Run(ctx, Container{Name: container, Image: testImage},
		func(fromBox io.ReadCloser, toBox io.WriteCloser) {
			_, _ = io.WriteString(toBox, "sleep\n")
			_, _ = io.Copy(io.Discard, fromBox)
		},
		func(line string) {
			logs.add(line)
			if line == "sleeping" {
				cancel()
			}
		})
	require.NoError(t, err)
	assert.NotZero(t, code, "a killed container does not exit with success")
	assert.Less(t, time.Since(started), 2*time.Minute)
	assert.False(t, exists(container))
}

func TestRunErrors(t *testing.T) {
	serve := func(fromBox io.ReadCloser, _ io.WriteCloser) { _, _ = io.Copy(io.Discard, fromBox) }
	ignore := func(string) {}

	d := newDocker(t)
	d.ShimBinary = filepath.Join(t.TempDir(), "missing")
	container := name(t)
	_, err := d.Run(context.Background(), Container{Name: container, Image: testImage}, serve, ignore)
	require.ErrorContains(t, err, "docker cp")
	assert.False(t, exists(container), "a container that never started is removed too")

	d = newDocker(t)
	_, err = d.Run(context.Background(), Container{Name: name(t), Image: testImage, Platform: "not/a-platform"}, serve, ignore)
	require.ErrorContains(t, err, "docker create")

	d.Bin = filepath.Join(t.TempDir(), "no-docker")
	_, err = d.Run(context.Background(), Container{Name: name(t), Image: testImage}, serve, ignore)
	require.Error(t, err)
	require.Error(t, d.Cleanup(context.Background()))
}

func TestCleanupRemovesLeftovers(t *testing.T) {
	d := newDocker(t)
	container := name(t)
	out, err := exec.Command("docker", "create", "--name", container, "--label", d.label(), "--network", "none", testImage, "true").CombinedOutput()
	require.NoError(t, err, string(out))
	require.True(t, exists(container))
	require.NoError(t, d.Cleanup(context.Background()))
	assert.False(t, exists(container))
}

func TestScanLines(t *testing.T) {
	var got []string
	scanLines(strings.NewReader("one\r\n\ntwo\n"+strings.Repeat("x", 100_000)), func(line string) { got = append(got, line) })
	require.Len(t, got, 3)
	assert.Equal(t, "one", got[0])
	assert.Equal(t, "two", got[1])
	assert.Len(t, got[2], 100_000)
}
