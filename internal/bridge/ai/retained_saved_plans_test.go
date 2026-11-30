package ai

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestRetainedSavedPlanArchiveHandoffRechecksExactRowAndIntake(t *testing.T) {
	ctx := context.Background()
	root, scope := pipelineDir(t), repositoryProtectionScope()
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	mount := model.MountID(uuid.NewString())
	producer := FailureScope{ConfigID: scope.ConfigID, MountID: mount, ProfileID: scope.Accounts[0].ProfileID, IdentityHash: scope.Accounts[0].IdentityHash}
	old, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer old.Close()
	page := intakeFixturePage(producer, 5)
	_, err = old.AcceptFailurePage(ctx, producer, page, 0)
	require.NoError(t, err)
	original := map[model.EntryID]Task{}
	for _, fact := range page.Items {
		task := intakeTask(t, old, fact.Target.EntryID)
		task.State = "validating"
		task.Capture = &model.AICapture{Expected: model.AIExpected{Target: task.Target, InputHash: task.InputHash}}
		task.Response = &model.AIResponse{Summary: "historical plan"}
		if fact.Target.EntryID == "entry-5" {
			task.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), Expected: task.Capture.Expected}
		}
		task, err = old.SaveTask(ctx, task)
		require.NoError(t, err)
		original[fact.Target.EntryID] = task
	}
	addLegacyField := func(repo *Repository, task Task, value string) {
		t.Helper()
		require.NoError(t, repo.update(ctx, func(tx *bolt.Tx) error {
			tasks := tx.Bucket([]byte("tasks"))
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(tasks.Get([]byte(task.ID)), &fields); err != nil {
				return err
			}
			fields["legacy_extension"], _ = json.Marshal(value)
			raw, err := json.Marshal(fields)
			if err != nil {
				return err
			}
			return tasks.Put([]byte(task.ID), raw)
		}))
	}
	addLegacyField(old, original["entry-1"], "keep raw material")
	req := RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
	before, err := old.RepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.NoError(t, old.Close())
	native, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &before, ChargeInstallation: uuid.NewString()})
	require.NoError(t, err)
	defer native.Close()
	repo := native.WithBudgetAdmission(func(context.Context, CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return CoordinatedBudgetUsage{}, nil, func() {}, nil
	})
	prepared, err := repo.PrepareOriginalSavedPlans(ctx, []FailureScope{producer})
	require.NoError(t, err)
	require.Len(t, prepared.rows, 4)
	// Writer lost before committing: plans are unchanged and the same private
	// content-addressed archive can be prepared again after a restart.
	again, err := repo.PrepareOriginalSavedPlans(ctx, []FailureScope{producer})
	require.NoError(t, err)
	require.Equal(t, prepared, again)
	require.NoError(t, repo.RequeueOriginalSavedPlans(ctx, prepared, nil))
	require.Equal(t, original["entry-1"], intakeTask(t, repo, "entry-1"))
	_, err = native.Cancel(ctx, original["entry-2"].ID)
	require.NoError(t, err)
	changed := page.Items[2]
	changed.Seq, changed.Generation, changed.EvidenceHash = 6, 2, "changed-within-original-episode"
	page.After, page.Next, page.Through, page.Items = 5, 6, 6, []model.AIFailure{changed}
	_, err = repo.ObserveRetainedFailurePage(ctx, producer, page)
	require.NoError(t, err)
	addLegacyField(native, original["entry-4"], "new raw record at the same revision")
	require.NoError(t, repo.RequeueOriginalSavedPlans(ctx, prepared, []FailureScope{producer}))
	eligible := intakeTask(t, repo, "entry-1")
	require.Equal(t, "waiting_slot", eligible.State)
	require.Equal(t, original["entry-1"].CycleID, eligible.CycleID)
	audit, err := repo.Evidence(ctx, eligible.ID)
	require.NoError(t, err)
	require.Equal(t, []Task{original["entry-1"]}, audit.Archived)
	raw, err := repo.Artifact(ctx, eligible.EvidenceArchive)
	require.NoError(t, err)
	var archive taskEvidenceArchive
	require.NoError(t, json.Unmarshal(raw, &archive))
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(archive.Task, &fields))
	require.JSONEq(t, `"keep raw material"`, string(fields["legacy_extension"]))
	require.Equal(t, "canceled", intakeTask(t, repo, "entry-2").State)
	for _, id := range []model.EntryID{"entry-3", "entry-4", "entry-5"} {
		require.Equal(t, original[id], intakeTask(t, repo, id))
	}
}
