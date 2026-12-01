package ai

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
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

func TestConnectionProbeFirstLegacyCheckHonorsCacheExpiry(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "current"
		if expired {
			name = "expired"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := pipelineDir(t)
			dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
			legacy, err := OpenRepository(dir)
			require.NoError(t, err)
			defer legacy.Close()
			settings := config.DefaultAISettings()
			settings.Mode, settings.Endpoint, settings.Model, settings.Revision = "diagnose", "https://example.test/v1/responses", "controlled-model", 1
			settings.Budgets.CycleCalls = 1
			original, err := legacy.Enqueue(ctx, model.AITarget{DiagnosticCycle: "probe:1"}, "probe", "1")
			require.NoError(t, err)
			now := time.Now().UTC()
			attempt, err := legacy.ReserveCall(ctx, original.CycleID, "diagnose", settings.Budgets, now)
			require.NoError(t, err)
			require.NoError(t, legacy.FinishCall(ctx, attempt, Usage{}, now))
			original.State = "completed"
			original, err = legacy.SaveTask(ctx, original)
			require.NoError(t, err)
			checkedAt := now.Add(-time.Hour)
			if expired {
				checkedAt = checkedAt.Add(-24 * time.Hour)
			}
			cached := ProbeResult{Level: "diagnose_only", Endpoint: settings.Endpoint, Model: settings.Model, ConfigRevision: settings.Revision,
				KeyRevision: settings.Revision, CheckedAt: checkedAt, ExpiresAt: checkedAt.Add(24 * time.Hour), ProtocolRevision: protocolRevision()}
			require.NoError(t, legacy.update(ctx, func(tx *bolt.Tx) error { return aiPut(tx, "meta", "probe", cached) }))
			require.NoError(t, legacy.Close())
			scope := repositoryProtectionScope()
			scope.Accounts = nil
			repo, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			defer repo.Close()
			before, err := repo.ConnectionProbeOwner(ctx, scope.ConfigID)
			require.NoError(t, err)
			require.Nil(t, before, "first call must adopt the actual old row")
			first, err := repo.EnqueueConnectionProbe(ctx, scope.ConfigID, settings)
			require.NoError(t, err)
			require.True(t, SameConnectionProbeOwner(original, first))
			require.Equal(t, original.Revision+1, first.Revision)
			if !expired {
				require.Equal(t, "completed", first.State)
				return
			}
			require.Equal(t, "queued", first.State, "an expired legacy cache must refresh on the first check")
			due, err := repo.DueTasks(ctx, now.Add(time.Second), 1)
			require.NoError(t, err)
			require.Equal(t, []Task{first}, due)
			_, err = repo.reserveConnectionProbeCall(ctx, first, "diagnose", settings.Budgets, now)
			require.ErrorIs(t, err, ErrBudget, "refresh cannot reset the old probe cycle")
		})
	}
}
