package ai

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestNativeHistoricalScanAndPruneRespectTaskProvenance(t *testing.T) {
	for _, mode := range []string{"unscanned_original_survives", "new_native_task_expires"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
			scope := repositoryProtectionScope()
			target := model.AITarget{Type: "file_entry", MountID: model.MountID(uuid.NewString()),
				ProfileID: scope.Accounts[0].ProfileID, EntryID: model.EntryID(uuid.NewString())}
			legacy, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { _ = legacy.Close() })
			old, err := legacy.Enqueue(ctx, target, "diagnose", "original")
			require.NoError(t, err)
			old, err = legacy.Cancel(ctx, old.ID)
			require.NoError(t, err)
			initial, err := legacy.RepositoryBootstrap(ctx, RepositoryBootstrapRequest{
				Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString(),
			})
			require.NoError(t, err)
			require.NoError(t, legacy.Close())

			r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{
				ExpectedBootstrap: &initial, ChargeInstallation: uuid.NewString(),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close() })
			if mode == "unscanned_original_survives" {
				require.NoError(t, r.Prune(ctx, time.Now().Add(9*24*time.Hour)))
				after, err := r.Task(ctx, old.ID)
				require.NoError(t, err, "a partial historical traversal cannot retire the original record")
				require.Equal(t, old, after)
				return
			}

			target.EntryID = model.EntryID(uuid.NewString())
			fresh, err := r.Enqueue(ctx, target, "diagnose", "fresh")
			require.NoError(t, err)
			fresh, err = r.Cancel(ctx, fresh.ID)
			require.NoError(t, err)
			page, err := r.ScanHistoricalTasks(ctx, 20)
			require.NoError(t, err)
			require.True(t, page.Scan.Complete)
			require.Len(t, page.Observations, 1, "a post-transition task must not enter legacy inventory")
			require.Equal(t, old.ID, page.Observations[0].TaskID)
			require.NoError(t, r.Prune(ctx, time.Now().Add(9*24*time.Hour)))
			_, err = r.Task(ctx, fresh.ID)
			require.ErrorIs(t, err, ErrNotFound)
			require.NoError(t, r.view(ctx, func(tx *bolt.Tx) error {
				require.Nil(t, tx.Bucket([]byte(nativeTaskAdmissionBucket)).Get([]byte(fresh.ID)))
				return nil
			}))
			_, err = r.Task(ctx, old.ID)
			require.NoError(t, err, "the inventoried original still has a durable owner")
		})
	}
}
