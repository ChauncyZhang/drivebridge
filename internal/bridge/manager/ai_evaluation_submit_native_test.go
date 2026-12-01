//go:build cmount && ((darwin && cgo) || windows)

package manager

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/rclone/rclone/cmd/cmount"
	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/fs"
	fsconfig "github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/require"
)

func TestNativeAIEvaluationSubmitUsesMount(t *testing.T) {
	if os.Getenv("DRIVEBRIDGE_NATIVE_ALLOW_MOUNT") != "1" {
		t.Skip("explicit native mount acceptance flag is required")
	}
	run := uuid.NewString()
	dir, err := model.AIEvaluationDirectory(run)
	require.NoError(t, err)
	backing := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(backing, "个人目录", dir), 0700))
	underlying := filepath.Join(backing, "个人目录", dir, model.AIEvaluationFileName)
	const before, after = "foreign suffix must be removed\n", "new exact bytes\n"
	require.NoError(t, os.WriteFile(underlying, []byte(before), 0600))
	point := ""
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		require.NoError(t, err)
		localPoint, err := os.MkdirTemp(filepath.Join(home, "Shared"), "DriveBridge-Evaluation-Save-")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, os.Remove(localPoint)) })
		point = localPoint
	}
	oldCache := fsconfig.GetCacheDir()
	require.NoError(t, fsconfig.SetCacheDir(t.TempDir()))
	t.Cleanup(func() { require.NoError(t, fsconfig.SetCacheDir(oldCache)) })
	backend, err := fs.NewFs(t.Context(), backing)
	require.NoError(t, err)
	options := vfscommon.Opt
	options.CacheMode, options.WriteBack = vfscommon.CacheModeFull, 0
	native := vfs.New(t.Context(), backend, &options)
	_, mount := mountlib.ResolveMountMethod("cmount")
	require.NotNil(t, mount)
	mountOptions := mountlib.Opt
	mountOptions.Daemon, mountOptions.AllowOther, mountOptions.AllowRoot = false, false, false
	if runtime.GOOS == "darwin" {
		mountOptions.NoAppleXattr = true
		mountOptions.ExtraOptions = []string{"local"}
	}
	_, unmount, actual, err := mount(native, point, &mountOptions)
	if err != nil {
		native.Shutdown()
		t.Fatal(err)
	}
	t.Cleanup(func() { require.NoError(t, unmount()) })
	if actual != "" {
		point = actual
	}
	root := point
	if runtime.GOOS == "windows" {
		require.True(t, isDrive(point) && len(point) == 2, "WinFsp must assign a drive letter")
		root += string(filepath.Separator)
	}
	visible := filepath.Join(root, "个人目录", dir, model.AIEvaluationFileName)
	require.Eventually(t, func() bool { _, err := os.Stat(visible); return err == nil }, 10*time.Second, 20*time.Millisecond)
	file, err := openEvaluationMountedFile(point, run, os.O_RDWR)
	require.NoError(t, err)
	defer file.Close()
	rootVolume, err := evaluationNativeRootVolume(point)
	require.NoError(t, err)
	require.True(t, evaluationHash(rootVolume, 32))
	fileVolume, err := evaluationNativeFileVolume(file, point)
	require.NoError(t, err)
	require.Equal(t, rootVolume, fileVolume)
	outside, err := os.Open(underlying)
	require.NoError(t, err)
	defer outside.Close()
	_, err = evaluationNativeFileVolume(outside, point)
	require.ErrorIs(t, err, ErrDriver, "the byte-identical backing file is outside the native mount")
	read, err := io.ReadAll(file)
	require.NoError(t, err)
	require.Equal(t, before, string(read))
	require.NoError(t, saveEvaluationMountedFile(file, len(read), []byte(after)))
	require.Eventually(t, func() bool {
		body, err := os.ReadFile(underlying)
		return err == nil && string(body) == after
	}, 10*time.Second, 20*time.Millisecond)
}
