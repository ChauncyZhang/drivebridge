package manager

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationPriorityUsesOnlyTheOriginalFixtureSave(t *testing.T) {
	ctx := t.Context()
	m, owner, stored := snapshotFixture(t)
	spec, err := m.spec(ctx, owner.Scope.MountID)
	require.NoError(t, err)
	spec.Remote.AccountRoot = true
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	account := evaluationAccountSHA256(spec)
	entries := map[string]model.EntryID{}
	for _, mode := range []string{"verified", "missing_marker", "deferred", "different_bytes"} {
		execution := uuid.NewString()
		dir, err := model.AIEvaluationDirectory(execution)
		require.NoError(t, err)
		mounted, err := model.AIEvaluationMountedDirectory(execution)
		require.NoError(t, err)
		_, err = stored.ObserveEntry(ctx, store.Observation{Remote: mounted, CloudName: dir,
			Token: "parent-" + mode, Kind: model.KindFolder})
		require.NoError(t, err)
		original, err := stored.ObserveEntry(ctx, store.Observation{Remote: mounted + "/" + model.AIEvaluationFileName,
			CloudName: model.AIEvaluationFileName, Token: "file-" + mode, Kind: model.KindFile})
		require.NoError(t, err)
		const body = "original fixture save"
		_, job, err := stored.Stage(ctx, original.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
		_, _, err = stored.Prepare(ctx, job.ID)
		require.NoError(t, err)
		require.NoError(t, stored.PauseJob(ctx, job.ID, model.StatusBlocked, "controlled_upload"))
		entries[mode] = original.ID
		if mode == "missing_marker" {
			continue
		}
		hash := digestEvaluationBytes([]byte(body))
		if mode == "different_bytes" {
			hash = digestEvaluationBytes([]byte("different saved bytes"))
		}
		source := model.AIEvaluationFailureRequest{ExecutionID: execution, LocalSHA256: hash, Generation: job.Generation,
			Target: model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: original.ID}}
		marker := map[string]any{"started_at": time.Now().UTC(), "binding": strings.Repeat("a", 64),
			"deferred": mode == "deferred", "source": source}
		require.NoError(t, atomicJSON(filepath.Join(root, "evaluation-submissions", account, execution+".json"), marker))
	}
	stop, err := m.serveWorker(&worker{manager: m, spec: spec, instance: uuid.NewString(), ready: true,
		services: &workerServices{store: stored}})
	require.NoError(t, err)
	defer stop()

	req := model.AIFailurePageRequest{MountID: owner.Scope.MountID, Limit: 100}
	var page model.AIFailurePage
	for range 5 {
		page, err = m.AIFailuresPage(ctx, owner.Scope.MountID, req)
		require.NoError(t, err)
		if page.Done {
			break
		}
	}
	require.True(t, page.Done)
	require.Len(t, page.Items, len(entries))
	for _, item := range page.Items {
		require.Equal(t, item.Target.EntryID == entries["verified"], item.Evaluation)
	}

	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: owner.Scope.MountID,
		ProfileID: owner.Scope.ProfileID, IdentityHash: owner.Scope.IdentityHash}
	for _, capacity := range []int{1, len(entries)} {
		directory, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		repo, err := ai.OpenRepository(filepath.Join(directory, "ai"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = repo.Close() })
		_, err = repo.AcceptFailurePage(ctx, scope, page, 0)
		require.NoError(t, err)
		require.NoError(t, repo.PromoteFailureWaiting(ctx, capacity, []ai.FailureScope{scope}))
		due, err := repo.DueTasks(ctx, time.Now().Add(time.Second), capacity)
		require.NoError(t, err)
		require.Len(t, due, capacity)
		require.NotEqual(t, entries["verified"], due[0].Target.EntryID)
		if capacity > 1 {
			require.Equal(t, entries["verified"], due[capacity-1].Target.EntryID)
		}
	}

	protection, err := stored.HistoryProtection(ctx)
	require.NoError(t, err)
	require.NoError(t, m.recordOwnership(owner))
	_, err = m.registerHistoryRoot(ctx, owner)
	require.NoError(t, err)
	_, err = m.bindHistoryRoot(ctx, owner, protection.Source)
	require.NoError(t, err)
	repo := newNativeRetainedReceiptRepository(t, ctx, m, root)
	defer repo.Close()
	first, next := page, page
	first.Items, next.Items = nil, nil
	for _, fact := range page.Items {
		if fact.Target.EntryID == entries["verified"] {
			first.Items = append(first.Items, fact)
			first.Next, first.Through, next.After = fact.Seq, fact.Seq, fact.Seq
		} else {
			next.Items = append(next.Items, fact)
		}
	}
	_, err = repo.AcceptFailurePage(ctx, scope, first, 0)
	require.NoError(t, err)
	require.NoError(t, repo.PromoteFailureWaiting(ctx, 1, []ai.FailureScope{scope}))
	ready, err := repo.DueTasks(ctx, time.Now().Add(time.Second), 1)
	require.NoError(t, err)
	require.Len(t, ready, 1)
	evaluation := ready[0]
	require.Equal(t, entries["verified"], evaluation.Target.EntryID)
	_, err = repo.AcceptFailurePage(ctx, scope, next, 0)
	require.NoError(t, err)
	require.NoError(t, repo.PromoteFailureWaiting(ctx, 1, []ai.FailureScope{scope}))
	evaluationAfter, err := repo.Task(ctx, evaluation.ID)
	require.NoError(t, err)
	require.Equal(t, "waiting_slot", evaluationAfter.State)
	require.Equal(t, evaluation.CycleID, evaluationAfter.CycleID)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls = 1
	chargeDay := time.Now().UTC()
	var charged model.EntryID
	runner := ai.Runner{Repository: repo, Process: func(ctx context.Context, task ai.Task) (ai.Task, error) {
		_, err := repo.ReserveCall(ctx, task.CycleID, "diagnose", limits, chargeDay)
		if err == nil {
			charged = task.Target.EntryID
		}
		task.State = "completed"
		return task, err
	}}
	require.NoError(t, runner.Tick(ctx))
	require.NotEmpty(t, charged)
	require.NotEqual(t, evaluation.Target.EntryID, charged)
	usage, err := repo.BudgetUsage(ctx, limits.DailyCalls, chargeDay)
	require.NoError(t, err)
	require.Equal(t, 1, usage.Used)

	tasks, err := repo.Tasks(ctx)
	require.NoError(t, err)
	for _, task := range tasks {
		if task.ID != evaluation.ID {
			_, err := repo.Cancel(ctx, task.ID)
			require.NoError(t, err)
		}
	}
	require.NoError(t, repo.PromoteFailureWaiting(ctx, 1, []ai.FailureScope{scope}))
	ready, err = repo.DueTasks(ctx, time.Now().Add(time.Second), 1)
	require.NoError(t, err)
	require.Len(t, ready, 1)
	require.Equal(t, evaluation.ID, ready[0].ID)
	require.Equal(t, evaluation.CycleID, ready[0].CycleID)
	_, err = repo.ReserveCall(ctx, evaluation.CycleID, "diagnose", limits, chargeDay)
	require.ErrorIs(t, err, ai.ErrBudget)
}
