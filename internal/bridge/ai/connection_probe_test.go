package ai

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestConnectionProbeKeepsOriginalLegacyTasksAndAllCycleCeilings(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	legacy, err := OpenRepository(dir)
	require.NoError(t, err)
	s := config.DefaultAISettings()
	s.Mode = "diagnose"
	s.Model = "controlled-model"
	s.Endpoint = "https://example.test/v1/responses"
	s.Budgets.CycleCalls = 2
	first, err := legacy.Enqueue(ctx, model.AITarget{DiagnosticCycle: "probe:1"}, "probe", "1")
	require.NoError(t, err)
	second, err := legacy.Enqueue(ctx, model.AITarget{DiagnosticCycle: "probe:2"}, "probe", "2")
	require.NoError(t, err)
	first, err = legacy.Cancel(ctx, first.ID)
	require.NoError(t, err)
	now := time.Now().UTC()
	for _, task := range []Task{first, second} {
		id, err := legacy.ReserveCall(ctx, task.CycleID, "diagnose", s.Budgets, now)
		require.NoError(t, err)
		require.NoError(t, legacy.FinishCall(ctx, id, Usage{}, now))
	}
	original := historicalOriginalRows(t, legacy)
	require.NoError(t, legacy.Close())
	scope := repositoryProtectionScope()
	scope.Accounts = nil
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	task, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
	require.NoError(t, err)
	require.Equal(t, second.ID, task.ID, "adoption cannot manufacture a replacement task")
	require.Equal(t, second.CycleID, task.CycleID)
	require.Equal(t, second.Target, task.Target, "original untyped target remains original evidence")
	for _, old := range []Task{first, second} {
		got, err := r.Task(ctx, old.ID)
		require.NoError(t, err)
		require.Equal(t, old.Target, got.Target)
		require.Equal(t, old.CycleID, got.CycleID)
		if old.ID == first.ID {
			require.Equal(t, old, got)
		}
	}
	_, err = r.reserveConnectionProbeCall(ctx, task, "diagnose", s.Budgets, now)
	var stop *BudgetError
	require.ErrorAs(t, err, &stop)
	require.Equal(t, "cycle_calls", stop.Dimension)
	require.Equal(t, int64(2), stop.Used)
	after := historicalOriginalRows(t, r)
	for key, value := range original {
		if key != "tasks:"+task.ID {
			require.Equal(t, value, after[key], key)
		}
	}
	s.Revision += 10
	again, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
	require.NoError(t, err)
	require.Equal(t, task.ID, again.ID)
	require.Equal(t, task.CycleID, again.CycleID)
}

func TestConnectionProbeIsConfigOwnedAndCancelSurvivesPruneAndReopen(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	scope.Accounts = nil
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	s := config.DefaultAISettings()
	s.Mode = "diagnose"
	task, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
	require.NoError(t, err)
	require.Equal(t, "connection_probe", task.Target.Type)
	require.Equal(t, scope.ConfigID, task.Target.RepositoryID)
	require.Empty(t, task.Target.MountID)
	require.Empty(t, task.Target.ProfileID)
	require.Empty(t, task.Target.EntryID)
	task, err = r.Cancel(ctx, task.ID)
	require.NoError(t, err)
	require.NoError(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)))
	require.NoError(t, r.Close())
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	s.Revision++
	again, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
	require.NoError(t, err)
	require.Equal(t, task.ID, again.ID)
	require.Equal(t, task.CycleID, again.CycleID)
	require.Equal(t, "canceled", again.State)
	due, err := r.DueTasks(ctx, time.Now().Add(time.Hour), 100)
	require.NoError(t, err)
	require.Empty(t, due)
}
