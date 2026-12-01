package manager

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAIRetainedQueuedTaskCanBeCanceledFromCurrentRunner(t *testing.T) {
	for _, mode := range []string{"offline", "live"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, owner, stored := snapshotFixture(t)
			entry, err := stored.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "controlled-object"})
			require.NoError(t, err)
			protection, err := stored.HistoryProtection(ctx)
			require.NoError(t, err)
			require.NoError(t, m.recordOwnership(owner))
			_, err = m.registerHistoryRoot(ctx, owner)
			require.NoError(t, err)
			_, err = m.bindHistoryRoot(ctx, owner, protection.Source)
			require.NoError(t, err)
			oldRoot, err := m.aiRoot(ctx)
			require.NoError(t, err)
			original := newNativeRetainedReceiptRepository(t, ctx, m, oldRoot)
			t.Cleanup(func() { _ = original.Close() })
			target := model.AITarget{
				Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: entry.ID,
			}
			task, err := original.Enqueue(ctx, target, "format", "original-input")
			require.NoError(t, err)
			inFlight, err := original.Enqueue(ctx, target, "format", "different-input")
			require.NoError(t, err)
			inFlight.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), Expected: model.AIExpected{Target: target}}
			inFlight.State = "executing"
			inFlight, err = original.SaveTask(ctx, inFlight)
			require.NoError(t, err)
			_, err = original.ReserveCall(ctx, task.CycleID, "diagnose", config.DefaultAISettings().Budgets, time.Now())
			require.NoError(t, err)
			if mode == "live" {
				stop, err := m.serveAI(ctx, oldRoot, original, nil, &ai.Runner{Repository: original})
				require.NoError(t, err)
				defer stop()
			} else {
				require.NoError(t, original.Close())
			}

			require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
				c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "relocated-ai")
				return nil
			}))
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			current := newNativeRetainedReceiptRepository(t, ctx, m, root)
			defer current.Close()
			stop, err := m.serveAI(ctx, root, current, nil, &ai.Runner{Repository: current})
			require.NoError(t, err)
			defer stop()

			request := struct {
				ID string `json:"id"`
			}{task.ID}
			var before, after, repeated ai.Task
			require.NoError(t, m.callAI(ctx, "/task", request, &before))
			require.Equal(t, "queued", before.State)
			if mode == "live" {
				stale, err := m.findRetainedHistoricalAITask(ctx, current, task.ID)
				require.NoError(t, err)
				claimed, err := original.ClaimNotification(ctx, uuid.NewString(), "separate-evidence")
				require.NoError(t, err)
				require.True(t, claimed)
				require.ErrorIs(t, callRetainedAI(ctx, stale.root, stale.observed, "/bootstrap/cancel-before-dispatch", stale.request, nil), model.ErrVersionChanged)
				require.NoError(t, m.callAI(ctx, "/task", request, &repeated))
				require.Equal(t, before, repeated)
			}
			require.NoError(t, m.callAI(ctx, "/cancel", request, &after))
			require.Equal(t, "canceled", after.State)
			require.True(t, after.CancellationRequested)
			require.Equal(t, task.ID, after.ID)
			require.Equal(t, task.CycleID, after.CycleID)
			require.Equal(t, before.Revision+1, after.Revision)
			require.NoError(t, m.callAI(ctx, "/cancel", request, &repeated))
			require.Equal(t, after, repeated)
			require.NoError(t, m.callAI(ctx, "/task", request, &repeated))
			require.Equal(t, after, repeated)
			request.ID = inFlight.ID
			require.ErrorIs(t, m.callAI(ctx, "/cancel", request, nil), model.ErrUnknownResult)
			if mode == "offline" {
				original = offlineCoordinatedChargeRepository(t, m, oldRoot)
			}
			originalTask, err := original.Task(ctx, inFlight.ID)
			require.NoError(t, err)
			require.Equal(t, inFlight, originalTask)
			if mode == "offline" {
				require.NoError(t, original.Close())
			}
			_, err = current.Task(ctx, task.ID)
			require.ErrorIs(t, err, ai.ErrNotFound)
			var usage ai.BudgetUsage
			require.NoError(t, m.callAI(ctx, "/budget-usage", nil, &usage))
			require.Equal(t, 1, usage.Used)
		})
	}
}
