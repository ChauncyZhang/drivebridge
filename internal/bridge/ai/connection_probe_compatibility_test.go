package ai

import (
	"context"
	"encoding/json"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/stretchr/testify/require"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestConnectionProbeOldProtectedWriterSkipsTargetAndRetainsCanceledOwner(t *testing.T) {
	binary := os.Getenv("DRIVEBRIDGE_TEST_OLD_PROBE_BINARY")
	if binary == "" {
		t.Skip("exact original protected3 compatibility binary required")
	}
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	s := config.DefaultAISettings()
	s.Mode = "diagnose"
	task, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
	require.NoError(t, err)
	header, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	for _, canceled := range []bool{false, true} {
		f := struct {
			Dir, Domain, TaskID, IndexKey, Source string
			Scope                                 RepositoryScope
			Canceled                              bool
		}{dir, domain, task.ID, connectionProbeKey(scope.ConfigID), header.Source, scope, canceled}
		raw, err := json.Marshal(f)
		require.NoError(t, err)
		file := filepath.Join(root, "compatibility.json")
		require.NoError(t, os.WriteFile(file, raw, 0600))
		run, cancel := context.WithTimeout(ctx, 15*time.Second)
		cmd := exec.CommandContext(run, binary, "-test.run=^TestCodexOldConnectionProbeCompatibility$")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_TEST_OLD_PROBE_CASE=" + file}
		out, err := cmd.CombinedOutput()
		cancel()
		require.NoError(t, err, "actual old writer: %s", out)
		r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: header.Source})
		require.NoError(t, err)
		got, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
		require.NoError(t, err)
		require.Equal(t, task.ID, got.ID)
		require.Equal(t, task.CycleID, got.CycleID)
		if canceled {
			require.Equal(t, "canceled", got.State)
		} else {
			_, err = r.Cancel(ctx, task.ID)
			require.NoError(t, err)
		}
		require.NoError(t, r.Close())
	}
}

func TestConnectionProbeConcurrentAdmissionKeepsOneOriginalOwner(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	scope.Accounts = nil
	r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	s := config.DefaultAISettings()
	s.Mode = "diagnose"
	type result struct {
		task Task
		err  error
	}
	results := make(chan result, 16)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
			results <- result{task, err}
		}()
	}
	wg.Wait()
	close(results)
	id, cycle := "", ""
	for result := range results {
		require.NoError(t, result.err)
		if id == "" {
			id, cycle = result.task.ID, result.task.CycleID
		}
		require.Equal(t, id, result.task.ID)
		require.Equal(t, cycle, result.task.CycleID)
	}
	tasks, err := r.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
}
