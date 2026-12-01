package history

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHistoryIndexColdBuildUsesOneGitMetadataStream(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv(scaleRootEnv, root)
	t.Setenv("DRIVEBRIDGE_HISTORY_SCALE_SMOKE", "60")
	TestHistoryMaintenanceScaleCorpus(t)
	original := scaleReadCorpus(t, root)
	binary := scaleOptions(root).GitExecutable
	if binary == "" {
		binary, err = exec.LookPath("git")
		require.NoError(t, err)
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	log := filepath.Join(root, "index-git-commands.log")
	t.Setenv("DRIVEBRIDGE_TEST_MAINTENANCE_BLOCK_GIT", binary)
	t.Setenv("DRIVEBRIDGE_TEST_HISTORY_INDEX_COMMANDS", log)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	opt := scaleOptions(root)
	opt.GitExecutable = exe
	r, err := Open(context.Background(), opt)
	require.NoError(t, err)
	versions, err := r.allVersions(context.Background())
	require.NoError(t, err)
	require.Len(t, versions, original.Versions)
	for i, v := range versions {
		require.Equal(t, uint64(i+1), v.Order)
		require.True(t, validHistoryOID(v.Commit))
	}
	launches, err := os.ReadFile(log)
	require.NoError(t, err)
	count := strings.Fields(string(launches))
	singles, batches := 0, 0
	for _, command := range count {
		if command == "batch" {
			batches++
		} else if command == "single" {
			singles++
		}
	}
	require.Equal(t, 0, singles, "cold index should not launch one child per commit")
	require.Equal(t, 1, batches)
	pinned, err := r.Read(context.Background(), versions[0].ID, "local")
	require.NoError(t, err)
	require.Len(t, pinned, scaleBodySize)
}
