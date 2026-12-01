package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
)

// TestShimBinaryNamesTheFileBehindALink covers a daemon that a package manager installs as a symlink.
func TestShimBinaryNamesTheFileBehindALink(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	file := filepath.Join(dir, "daemon")
	require.NoError(t, os.WriteFile(file, []byte("binary"), 0o755))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(file, link))

	cfg := &config.Config{}
	cfg.Sandbox.ShimBinary = link
	got, err := shimBinary(cfg)
	require.NoError(t, err)
	assert.Equal(t, file, got)

	cfg.Sandbox.ShimBinary = filepath.Join(dir, "missing")
	_, err = shimBinary(cfg)
	require.ErrorContains(t, err, "<sandbox shim-binary>")

	cfg.Sandbox.ShimBinary = ""
	self, err := shimBinary(cfg)
	require.NoError(t, err)
	info, err := os.Lstat(self)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "the daemon's own path is a file, not a link")
}
