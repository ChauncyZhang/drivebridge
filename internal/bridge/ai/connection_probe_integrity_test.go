package ai

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"path/filepath"
	"testing"
	"time"
)

func legacyConnectionProbeFixture(t *testing.T) (*Repository, Task, Task, config.AISettings) {
	t.Helper()
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	old, err := OpenRepository(dir)
	require.NoError(t, err)
	first, err := old.Enqueue(ctx, model.AITarget{DiagnosticCycle: "probe:1"}, "probe", "1")
	require.NoError(t, err)
	second, err := old.Enqueue(ctx, model.AITarget{DiagnosticCycle: "probe:2"}, "probe", "2")
	require.NoError(t, err)
	require.NoError(t, old.Close())
	scope := repositoryProtectionScope()
	scope.Accounts = nil
	r, err := OpenProtectedRepository(ctx, dir, scope, filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	s := config.DefaultAISettings()
	s.Mode = "diagnose"
	return r, first, second, s
}

func TestConnectionProbeRejectsNegativeAndOverflowingOriginalCounters(t *testing.T) {
	for _, damage := range []string{"negative", "overflow"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			r, first, second, s := legacyConnectionProbeFixture(t)
			task, err := r.EnqueueConnectionProbe(ctx, r.protection.scope.ConfigID, s)
			require.NoError(t, err)
			require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
				count := budgetCount{Calls: -1}
				if damage == "overflow" {
					count.Calls = int(^uint(0) >> 1)
				}
				if err := aiPut(tx, "budgets", "cycle:"+first.CycleID, count); err != nil {
					return err
				}
				return aiPut(tx, "budgets", "cycle:"+second.CycleID, count)
			}))
			before := historicalOriginalRows(t, r)
			_, err = r.reserveConnectionProbeCall(ctx, task, "diagnose", s.Budgets, time.Now())
			require.ErrorIs(t, err, ErrEvidenceIntegrity, "corrupt counters cannot create credit")
			require.Equal(t, before, historicalOriginalRows(t, r))
		})
	}
}

func TestConnectionProbeRecoversOnlyMissingOwnerIndexFromOriginalArtifact(t *testing.T) {
	ctx := context.Background()
	r, _, _, s := legacyConnectionProbeFixture(t)
	task, err := r.EnqueueConnectionProbe(ctx, r.protection.scope.ConfigID, s)
	require.NoError(t, err)
	before := historicalOriginalRows(t, r)
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("task_keys")).Delete([]byte(connectionProbeKey(r.protection.scope.ConfigID)))
	}))
	got, err := r.EnqueueConnectionProbe(ctx, r.protection.scope.ConfigID, s)
	require.NoError(t, err)
	require.Equal(t, task, got, "missing index does not authorize rearchiving/revising the original owner")
	require.Equal(t, before, historicalOriginalRows(t, r))
}

type connectionProbePublicationContext struct {
	context.Context
	r       *Repository
	id      string
	removed bool
}

func (c *connectionProbePublicationContext) Err() error {
	paths, _ := filepath.Glob(filepath.Join(c.r.dir, "artifacts", "*"))
	if !c.removed && len(paths) > 0 {
		c.removed = true
		_ = c.r.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("tasks")).Delete([]byte(c.id)) })
	}
	return c.Context.Err()
}
func TestConnectionProbeDoesNotRecreateRetiredOriginalDuringArchivePublication(t *testing.T) {
	r, _, original, s := legacyConnectionProbeFixture(t)
	ctx := &connectionProbePublicationContext{Context: context.Background(), r: r, id: original.ID}
	task, err := r.EnqueueConnectionProbe(ctx, r.protection.scope.ConfigID, s)
	require.True(t, ctx.removed, "retirement must occur after actual immutable artifact publication")
	require.Error(t, err)
	require.Empty(t, task.ID)
	var count int
	require.NoError(t, r.db.View(func(tx *bolt.Tx) error { count = tx.Bucket([]byte("tasks")).Stats().KeyN; return nil }))
	require.Equal(t, 1, count, "known missing owner cannot be recreated as a fresh probe")
}

func TestConnectionProbeRejectsProbeLabelOnAnOriginalMutationIntent(t *testing.T) {
	ctx := context.Background()
	r, _, second, s := legacyConnectionProbeFixture(t)
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
		second.Apply = &model.AIApplyRequest{RequestID: "original-unknown-intent"}
		return aiPut(tx, "tasks", second.ID, second)
	}))
	before := historicalOriginalRows(t, r)
	task, err := r.EnqueueConnectionProbe(ctx, r.protection.scope.ConfigID, s)
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	require.Empty(t, task.ID)
	require.Equal(t, before, historicalOriginalRows(t, r), "unknown mutation cannot become synthetic probe authority")
}
