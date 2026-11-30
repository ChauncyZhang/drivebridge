//go:build !windows

package auth

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReferenceInventoryNonregularHelper(t *testing.T) {
	root := os.Getenv("DRIVEBRIDGE_REFERENCE_FIFO_FIXTURE")
	if root == "" {
		t.Skip("subprocess special-file fault helper")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := ReadReferenceInventory(ctx, root)
	require.Error(t, err)
	os.Exit(69)
}

func TestReferenceInventoryRejectsFIFOWithoutBlockingOpen(t *testing.T) {
	root := privateTemp(t)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "auth"), 0700))
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "auth", "registry.json"), 0600))
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestReferenceInventoryNonregularHelper$")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_REFERENCE_FIFO_FIXTURE=" + root}
	out, err := cmd.CombinedOutput()
	var stopped *exec.ExitError
	require.True(t, errors.As(err, &stopped), "%s", out)
	require.Equal(t, 69, stopped.ExitCode(), "reader blocked opening a special file instead of rejecting it: %s", out)
}
