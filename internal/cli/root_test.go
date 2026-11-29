package cli

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRootHelp(t *testing.T) {
	rootCmd.SetArgs([]string{"--help"})
	require.NoError(t, Execute("test"))
}
