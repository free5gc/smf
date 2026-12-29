package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartupFailureExitCode(t *testing.T) {
	if path := os.Getenv("SMF_TEST_MISSING_CONFIG"); path != "" {
		os.Args = []string{"smf", "-c", path}
		main()
		return
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStartupFailureExitCode$")
	cmd.Env = append(os.Environ(), "SMF_TEST_MISSING_CONFIG="+filepath.Join(t.TempDir(), "missing.yaml"))
	output, err := cmd.CombinedOutput()
	require.Contains(t, string(output), "SMF Run error")
	require.Error(t, err)
	require.Equal(t, 1, cmd.ProcessState.ExitCode())
}
