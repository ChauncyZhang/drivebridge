package ai

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestHistoricalTaskInventoryRejectsDamagedCheckpointAndObservation(t *testing.T) {
	for _, damage := range []string{"scope", "schema", "round", "after", "observation_source", "observation_round", "observation_key", "observation_task", "observation_disposition", "lost_inventory", "lost_cursor"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			f := originalTargetBindingFixture(t, "stopped")
			page, err := f.repo.ScanHistoricalTasks(ctx, 500)
			require.NoError(t, err)
			before := historicalOriginalRows(t, f.repo)
			require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
				s := page.Scan
				row := page.Observations[0]
				switch damage {
				case "scope":
					s.ScopeHash = hashBytes([]byte("foreign-account-roster"))
				case "schema":
					s.SchemaVersion++
				case "round":
					s.Round = 0
				case "after":
					s.After = []byte("zzzzzz")
				case "observation_source":
					row.Source = "foreign-source"
				case "observation_round":
					row.ObservedRound++
				case "observation_key":
					row.Key = []byte("another-original-task")
				case "observation_task":
					row.TaskID = "another-original-task"
				case "observation_disposition":
					row.Disposition = "completed"
				case "lost_inventory":
					return tx.DeleteBucket([]byte(historicalTaskInventoryBucket))
				case "lost_cursor":
					return tx.Bucket([]byte("meta")).Delete([]byte(historicalTaskScanKey))
				}
				require.NoError(t, aiPut(tx, "meta", historicalTaskScanKey, s))
				return aiPut(tx, historicalTaskInventoryBucket, string(page.Observations[0].Key), row)
			}))
			_, err = f.repo.HistoricalTaskInventory(ctx, nil, 500)
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
			require.ErrorIs(t, f.repo.Prune(ctx, time.Now().Add(8*24*time.Hour)), ErrEvidenceIntegrity)
			require.Equal(t, before, historicalOriginalRows(t, f.repo), "damaged observation is never permission to delete or rewrite original evidence")
		})
	}
}

func TestHistoricalTaskInventoryRequiresProtectedSourceAndBoundsEmptyTraversal(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	legacy, err := OpenRepository(filepath.Join(root, "legacy"))
	require.NoError(t, err)
	defer legacy.Close()
	_, err = legacy.ScanHistoricalTasks(ctx, 1)
	require.ErrorIs(t, err, ErrRepositoryProtectionRequired)
	_, err = legacy.HistoricalTaskInventory(ctx, nil, 1)
	require.ErrorIs(t, err, ErrRepositoryProtectionRequired)
	r, err := OpenProtectedRepository(ctx, filepath.Join(root, "protected"), repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	for _, limit := range []int{-1, 0, 501} {
		_, err = r.ScanHistoricalTasks(ctx, limit)
		require.Error(t, err)
		_, err = r.HistoricalTaskInventory(ctx, nil, limit)
		require.Error(t, err)
	}
	initial, err := r.HistoricalTaskInventory(ctx, nil, 1)
	require.NoError(t, err)
	require.True(t, initial.Complete)
	require.False(t, initial.Scan.Complete, "an empty unstarted lookup cannot claim original traversal completed")
	for round := uint64(1); round <= 2; round++ {
		page, err := r.ScanHistoricalTasks(ctx, 500)
		require.NoError(t, err)
		require.True(t, page.Scan.Complete)
		require.Equal(t, round, page.Scan.Round)
		require.Empty(t, page.Observations)
		require.Empty(t, page.Scan.After)
		require.Empty(t, page.Scan.Through)
	}
	require.NoError(t, r.db.View(func(tx *bolt.Tx) error {
		var s HistoricalTaskScan
		require.NoError(t, json.Unmarshal(tx.Bucket([]byte("meta")).Get([]byte(historicalTaskScanKey)), &s))
		require.Equal(t, uint64(2), s.Round)
		return nil
	}))
}
