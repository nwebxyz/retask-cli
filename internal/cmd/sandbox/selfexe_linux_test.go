//go:build linux

package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Reproduces what upgrade.Stage does to the running binary on Linux and checks
// the restart path still names the (new) binary at the original location.
func TestStartupExecutableSurvivesRenameAside(t *testing.T) {
	exe := startupExecutable
	require.NotEmpty(t, exe)
	backup := filepath.Join(filepath.Dir(exe), "."+filepath.Base(exe)+".old")
	require.NoError(t, os.Rename(exe, backup))
	t.Cleanup(func() { _ = os.Rename(backup, exe) })
	require.NoError(t, os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755))
	t.Cleanup(func() { _ = os.Remove(exe) })

	now, err := os.Executable()
	require.NoError(t, err)
	assert.Equal(t, backup, now, "os.Executable follows the renamed inode on Linux (why the path is captured at startup)")

	path, _, _, err := restartArgv()
	require.NoError(t, err)
	assert.Equal(t, exe, path, "the restart must exec the binary now at the original path")
}
