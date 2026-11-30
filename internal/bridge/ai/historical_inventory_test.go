package ai

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func historicalOriginalRows(t *testing.T, r *Repository) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, r.db.View(func(tx *bolt.Tx) error {
		for _, name := range []string{"tasks", "budgets", "attempts"} {
			require.NoError(t, tx.Bucket([]byte(name)).ForEach(func(k, v []byte) error {
				out[name+":"+string(k)] = string(v)
				return nil
			}))
		}
		return nil
	}))
	return out
}

func TestHistoricalTaskScanActualOldRowsResumeAndRetainOriginalUsage(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	original := produceOldRepository(t, dir)
	scope := repositoryProtectionScope()
	domain := filepath.Join(root, "domain")
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	before := historicalOriginalRows(t, r)
	first, err := r.ScanHistoricalTasks(ctx, 1)
	require.NoError(t, err)
	require.Len(t, first.Observations, 1)
	require.False(t, first.Scan.Complete)
	require.Equal(t, uint64(1), first.Scan.Round)
	require.NotEmpty(t, first.Scan.Source)
	seen := map[string]bool{first.Observations[0].TaskID: true}
	require.NoError(t, r.Close())
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: first.Scan.Source})
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		page, e := r.ScanHistoricalTasks(ctx, 1)
		require.NoError(t, e)
		require.Len(t, page.Observations, 1)
		require.Equal(t, first.Scan.Source, page.Scan.Source)
		require.Equal(t, uint64(1), page.Scan.Round)
		row := page.Observations[0]
		require.False(t, seen[row.TaskID], "a resumed scan cannot silently start from its first row")
		seen[row.TaskID] = true
		require.Equal(t, i == 2, page.Scan.Complete)
	}
	for _, task := range original.Tasks {
		require.True(t, seen[task.ID], "old stopped/canceled/uncertain rows must not be filtered out")
		got, e := r.Task(ctx, task.ID)
		require.NoError(t, e)
		require.Equal(t, task, got)
	}
	var after []byte
	var rows []HistoricalTaskObservation
	for {
		page, e := r.HistoricalTaskInventory(ctx, after, 2)
		require.NoError(t, e)
		require.LessOrEqual(t, len(page.Observations), 2)
		rows = append(rows, page.Observations...)
		if page.Complete {
			break
		}
		require.NotEqual(t, after, page.Next)
		after = page.Next
	}
	require.Len(t, rows, 4)
	for _, row := range rows {
		require.Equal(t, before["tasks:"+string(row.Key)], before["tasks:"+row.TaskID])
		require.Equal(t, hashBytes([]byte(before["tasks:"+row.TaskID])), row.RawHash)
		require.Equal(t, uint64(1), row.ObservedRound)
		require.Equal(t, "waiting_binding", row.Disposition)
	}
	next, err := r.ScanHistoricalTasks(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(2), next.Scan.Round)
	require.Equal(t, before, historicalOriginalRows(t, r), "scan/restart/new round cannot create tasks, mutate original state or buy more budget")
}

func TestHistoricalTaskScanMalformedAndUnresolvedRowsCannotStarveLaterRows(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "canceled")
	keys := []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003"}
	require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("tasks"))
		require.NoError(t, b.Put([]byte(keys[0]), []byte(`{"broken":`)))
		probe := Task{ID: keys[1], Revision: 1, State: "stopped", CycleID: "original-accountless-probe"}
		require.NoError(t, aiPut(tx, "tasks", probe.ID, probe))
		history := Task{ID: keys[2], Revision: 1, Target: model.AITarget{Type: "profile_history", ProfileID: f.scope.Accounts[0].ProfileID, RepositoryID: "original-history"}, State: "waiting_maintenance", CycleID: "original-history-cycle"}
		return aiPut(tx, "tasks", history.ID, history)
	}))
	before := historicalOriginalRows(t, f.repo)
	seen := map[string]HistoricalTaskObservation{}
	for i := 0; i < 4; i++ {
		page, err := f.repo.ScanHistoricalTasks(ctx, 1)
		require.NoError(t, err)
		require.Len(t, page.Observations, 1)
		row := page.Observations[0]
		seen[string(row.Key)] = row
		require.Equal(t, i == 3, page.Scan.Complete)
	}
	require.Equal(t, "invalid_task", seen[keys[0]].Disposition)
	require.Equal(t, hashBytes([]byte(`{"broken":`)), seen[keys[0]].RawHash)
	require.Equal(t, "waiting_identity", seen[keys[1]].Disposition)
	require.Equal(t, "waiting_verification", seen[keys[2]].Disposition)
	require.Equal(t, f.task.ID, seen[f.task.ID].TaskID)
	require.Equal(t, before, historicalOriginalRows(t, f.repo))
}

func TestHistoricalTaskScanNewKeysWaitForNextRoundAndMissingRowsRemainUnproven(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "stopped")
	first, err := f.repo.ScanHistoricalTasks(ctx, 1)
	require.NoError(t, err)
	require.True(t, first.Scan.Complete)
	newIDs := []string{"00000000-0000-4000-8000-000000000001", "ffffffff-ffff-4fff-8fff-ffffffffffff"}
	require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
		for _, id := range newIDs {
			task := f.task
			task.ID, task.CycleID = id, "original-cycle-for-"+id
			require.NoError(t, aiPut(tx, "tasks", id, task))
		}
		return nil
	}))
	second, err := f.repo.ScanHistoricalTasks(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(2), second.Scan.Round)
	require.False(t, second.Scan.Complete)
	require.Equal(t, newIDs[0], second.Observations[0].TaskID)
	// A key inserted behind the cursor is observed on the following round;
	// completing a traversal is never a fresh final protection snapshot.
	lateID := "00000000-0000-4000-8000-000000000000"
	require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
		task := f.task
		task.ID = lateID
		require.NoError(t, aiPut(tx, "tasks", lateID, task))
		return tx.Bucket([]byte("tasks")).Delete([]byte(f.task.ID))
	}))
	last, err := f.repo.ScanHistoricalTasks(ctx, 500)
	require.NoError(t, err)
	require.True(t, last.Scan.Complete)
	for _, row := range last.Observations {
		require.NotEqual(t, lateID, row.TaskID)
	}
	next, err := f.repo.ScanHistoricalTasks(ctx, 500)
	require.NoError(t, err)
	require.Equal(t, uint64(3), next.Scan.Round)
	var ids []string
	for _, row := range next.Observations {
		ids = append(ids, row.TaskID)
	}
	sort.Strings(ids)
	require.Equal(t, []string{lateID, newIDs[0], newIDs[1]}, ids)
	inventory, err := f.repo.HistoricalTaskInventory(ctx, nil, 500)
	require.NoError(t, err)
	require.Len(t, inventory.Observations, 4)
	for _, row := range inventory.Observations {
		if row.TaskID == f.task.ID {
			require.Equal(t, uint64(1), row.ObservedRound)
			require.Equal(t, "stopped", row.State)
			require.Equal(t, "waiting_binding", row.Disposition, "disappearance cannot become a successful repair")
		}
	}
}

func TestHistoricalTaskScanAdmissionAndCursorIdentity(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "queued")
	_, err := f.repo.ScanHistoricalTasks(ctx, 0)
	require.Error(t, err)
	release, err := platform.AcquireHistoryProtectionAt(ctx, f.domain, f.scope.Accounts[0].IdentityHash, false)
	require.NoError(t, err)
	defer release()
	writer, err := f.repo.db.Begin(true)
	require.NoError(t, err)
	limited, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := f.repo.ScanHistoricalTasks(limited, 1); done <- e }()
	select {
	case err = <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		_ = writer.Rollback()
		t.Fatal("historical scanner waited on a local writer before account admission")
	}
	require.NoError(t, writer.Rollback())
	release()
	page, err := f.repo.ScanHistoricalTasks(ctx, 1)
	require.NoError(t, err)
	page.Scan.Source = "11111111-1111-4111-8111-111111111111"
	require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error { return aiPut(tx, "meta", "historical_task_scan_v1", page.Scan) }))
	_, err = f.repo.ScanHistoricalTasks(ctx, 1)
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	_, err = f.repo.HistoricalTaskInventory(ctx, nil, 1)
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	require.NoError(t, f.repo.db.View(func(tx *bolt.Tx) error {
		var retained map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(tx.Bucket([]byte("meta")).Get([]byte("historical_task_scan_v1")), &retained))
		require.Equal(t, `"11111111-1111-4111-8111-111111111111"`, string(retained["source"]))
		return nil
	}))
}

func TestHistoricalTaskInventoryProtectsOriginalRowsDuringPrune(t *testing.T) {
	for _, timing := range []string{"existing_reference", "new_after_snapshot"} {
		t.Run(timing, func(t *testing.T) {
			ctx := context.Background()
			f := originalTargetBindingFixture(t, "stopped")
			task := Task{ID: uuid.NewString(), Revision: 1, Target: f.task.Target, CycleID: "original-uncharged-cycle", State: "stopped", UpdatedAt: time.Now().UTC().Add(-9 * 24 * time.Hour)}
			require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
				require.NoError(t, indexTaskTx(tx, task, nil))
				return aiPut(tx, "tasks", task.ID, task)
			}))
			if timing == "existing_reference" {
				_, err := f.repo.ScanHistoricalTasks(ctx, 500)
				require.NoError(t, err)
			}
			triggered := false
			var pruneCtx context.Context = ctx
			if timing == "new_after_snapshot" {
				pruneCtx = &bindingPublicationContext{Context: ctx, dir: f.repo.dir, beforePublish: func() {
					triggered = true
					_, err := f.repo.ScanHistoricalTasks(ctx, 500)
					require.NoError(t, err)
				}}
			}
			require.NoError(t, f.repo.Prune(pruneCtx, time.Now().Add(8*24*time.Hour)))
			current, err := f.repo.Task(ctx, task.ID)
			require.NoError(t, err, "historical observation must not outlive a deleted original uncharged task")
			if timing == "new_after_snapshot" {
				require.True(t, triggered, "actual archive publication precedes the new reference and final deletion transaction")
				require.Equal(t, task, current, "newly referenced original stays unchanged until its own archive is ready")
				require.NoError(t, f.repo.Prune(ctx, time.Now().Add(8*24*time.Hour)))
			}
			evidence, err := f.repo.Evidence(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task, evidence.Archived[0])
			require.Equal(t, "stopped", evidence.Current.State)
			require.Equal(t, task.CycleID, evidence.Current.CycleID)
		})
	}
}

type historicalScanCancelContext struct {
	context.Context
	checks int
}

func (c *historicalScanCancelContext) Err() error {
	c.checks++
	if c.checks == 3 {
		return context.Canceled
	}
	return nil
}

func TestHistoricalTaskScanCancellationRollsBackObservationsAndCursor(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "stopped")
	require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
		for i := 0; i < 3; i++ {
			task := f.task
			task.ID = uuid.NewString()
			require.NoError(t, aiPut(tx, "tasks", task.ID, task))
		}
		return nil
	}))
	before := historicalOriginalRows(t, f.repo)
	beforeInventory, err := f.repo.HistoricalTaskInventory(ctx, nil, 500)
	require.NoError(t, err)
	limited := &historicalScanCancelContext{Context: ctx}
	// The public scanner invokes this exact transaction body. Keep the real
	// outer account admission, but inject cancellation only inside that body,
	// after two observations were written into the uncommitted transaction.
	err = f.repo.update(ctx, func(tx *bolt.Tx) error {
		var page HistoricalTaskScanPage
		return f.repo.scanHistoricalTasksTx(limited, tx, 500, false, &page)
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 3, limited.checks)
	afterInventory, err := f.repo.HistoricalTaskInventory(ctx, nil, 500)
	require.NoError(t, err)
	require.Equal(t, beforeInventory, afterInventory)
	require.Equal(t, before, historicalOriginalRows(t, f.repo))
	require.NoError(t, f.repo.db.View(func(tx *bolt.Tx) error {
		require.Nil(t, tx.Bucket([]byte(historicalTaskInventoryBucket)))
		require.Nil(t, tx.Bucket([]byte("meta")).Get([]byte(historicalTaskScanKey)))
		return nil
	}))
}

func TestHistoricalTaskScanLargeOriginalRowBoundsEachPageWithoutSkipping(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "queued")
	large := f.task
	large.ID = "00000000-0000-4000-8000-000000000001"
	large.State = "verifying"
	large.Apply = &model.AIApplyRequest{RequestID: "original-unknown-pending-request"}
	large.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte(strings.Repeat("large-original-body", 100000))}}}
	require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error { return aiPut(tx, "tasks", large.ID, large) }))
	before := historicalOriginalRows(t, f.repo)
	first, err := f.repo.ScanHistoricalTasks(ctx, 500)
	require.NoError(t, err)
	require.Len(t, first.Observations, 1, "one large original record must not combine with hundreds more in a shared admission")
	require.False(t, first.Scan.Complete)
	require.Equal(t, large.ID, first.Observations[0].TaskID)
	require.True(t, first.Observations[0].HasApply)
	require.Equal(t, "verifying", first.Observations[0].State)
	second, err := f.repo.ScanHistoricalTasks(ctx, 500)
	require.NoError(t, err)
	require.Len(t, second.Observations, 1)
	require.Equal(t, f.task.ID, second.Observations[0].TaskID)
	require.True(t, second.Scan.Complete)
	require.Equal(t, before, historicalOriginalRows(t, f.repo))
}

func TestHistoricalTaskScanDoesNotAddOversizeRowToPartialPage(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "queued")
	ids := []string{"00000000-0000-4000-8000-000000000000", "00000000-0000-4000-8000-000000000001", f.task.ID}
	require.NoError(t, f.repo.db.Update(func(tx *bolt.Tx) error {
		for i, id := range ids[:2] {
			task := f.task
			task.ID, task.Capture = id, nil
			if i == 1 {
				task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte(strings.Repeat("large-original-body", 100000))}}}
			}
			require.NoError(t, aiPut(tx, "tasks", id, task))
		}
		return nil
	}))
	for i, id := range ids {
		page, err := f.repo.ScanHistoricalTasks(ctx, 500)
		require.NoError(t, err)
		require.Len(t, page.Observations, 1, "an oversized original row needs its own page")
		require.Equal(t, id, page.Observations[0].TaskID)
		require.Equal(t, i == 2, page.Scan.Complete)
	}
}
