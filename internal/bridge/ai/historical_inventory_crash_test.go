package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type historicalScanCrashFixture struct {
	Dir, Domain, Source, Result string
	Scope                       RepositoryScope
}

func TestHistoricalTaskScanCrashHelper(t *testing.T) {
	file := os.Getenv("DRIVEBRIDGE_HISTORICAL_SCAN_CRASH_FIXTURE")
	if file == "" {
		t.Skip("subprocess fault helper")
	}
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	var f historicalScanCrashFixture
	require.NoError(t, json.Unmarshal(raw, &f))
	r, err := OpenProtectedRepository(context.Background(), f.Dir, f.Scope, f.Domain, RepositoryOptions{ExpectedSource: f.Source})
	require.NoError(t, err)
	page, err := r.ScanHistoricalTasks(context.Background(), 1)
	require.NoError(t, err)
	raw, err = json.Marshal(page)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f.Result, raw, 0600))
	os.Exit(68) // committed continuation, no Repository.Close or delivery reply
}

func TestHistoricalTaskScanProcessExitRetainsOriginalContinuation(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "verifying")
	second := f.task
	second.ID, second.CycleID, second.State = uuid.NewString(), "another-original-cycle", "canceled"
	require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
		require.NoError(t, indexTaskTx(tx, second, nil))
		return aiPut(tx, "tasks", second.ID, second)
	}))
	before := historicalOriginalRows(t, f.repo)
	identity, err := f.repo.ProtectionIdentity(ctx)
	require.NoError(t, err)
	file := filepath.Join(filepath.Dir(f.repo.dir), "scan-crash.json")
	input := historicalScanCrashFixture{Dir: f.repo.dir, Domain: f.domain, Source: identity.Source, Result: file + ".result", Scope: f.scope}
	raw, err := json.Marshal(input)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, raw, 0600))
	require.NoError(t, f.repo.Close())
	exe, err := os.Executable()
	require.NoError(t, err)
	limited, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	child := exec.CommandContext(limited, exe, "-test.run=^TestHistoricalTaskScanCrashHelper$")
	child.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_HISTORICAL_SCAN_CRASH_FIXTURE=" + file}
	out, err := child.CombinedOutput()
	var stopped *exec.ExitError
	require.True(t, errors.As(err, &stopped), "%s", out)
	require.Equal(t, 68, stopped.ExitCode(), "%s", out)
	raw, err = os.ReadFile(input.Result)
	require.NoError(t, err)
	var first HistoricalTaskScanPage
	require.NoError(t, json.Unmarshal(raw, &first))
	require.Len(t, first.Observations, 1)
	r, err := OpenProtectedRepository(ctx, input.Dir, input.Scope, input.Domain, RepositoryOptions{ExpectedSource: input.Source})
	require.NoError(t, err)
	defer r.Close()
	retained, err := r.HistoricalTaskInventory(ctx, nil, 1)
	require.NoError(t, err)
	require.Equal(t, first.Scan, retained.Scan)
	require.Equal(t, first.Observations, retained.Observations)
	resumed, err := r.ScanHistoricalTasks(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), resumed.Scan.Round)
	require.True(t, resumed.Scan.Complete)
	require.Len(t, resumed.Observations, 1)
	require.NotEqual(t, first.Observations[0].TaskID, resumed.Observations[0].TaskID)
	require.Equal(t, before, historicalOriginalRows(t, r))
}
