package ai

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestOriginalRetainedApplyConsumesOnlyFreshIntentOnce(t *testing.T) {
	for _, mode := range []string{"unowned_intent", "cancel_before_issue", "issue_once"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			root, scope := pipelineDir(t), repositoryProtectionScope()
			producer := FailureScope{ConfigID: scope.ConfigID, MountID: model.MountID(uuid.NewString()), ProfileID: scope.Accounts[0].ProfileID, IdentityHash: scope.Accounts[0].IdentityHash}
			repo, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, filepath.Join(root, "domain"),
				RepositoryOptions{ChargeInstallation: uuid.NewString()})
			require.NoError(t, err)
			defer repo.Close()
			active := repo.WithBudgetAdmission(func(context.Context, CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
				return CoordinatedBudgetUsage{}, nil, func() {}, nil
			})
			store := RetainedStore{Scope: producer, Source: uuid.NewString()}
			retained := active.WithRetainedStore(store)
			_, err = repo.AcceptFailurePage(ctx, producer, intakeFixturePage(producer, 1), 1)
			require.NoError(t, err)
			task := intakeTask(t, repo, "entry-1")
			task.Capture = &model.AICapture{Expected: model.AIExpected{Target: task.Target, PolicyRevision: 7, InputHash: task.InputHash}}
			task.State = "executing"
			task.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), Expected: task.Capture.Expected, ValidationID: uuid.NewString(), CandidateHash: "controlled-candidate"}
			writer := retained
			if mode == "unowned_intent" {
				writer = repo
			}
			task, err = writer.SaveTask(ctx, task)
			require.NoError(t, err)
			now := time.Now()
			if mode == "unowned_intent" {
				_, err = retained.IssueRetainedDispatch(ctx, task, 7, now, nil)
				require.ErrorIs(t, err, model.ErrVersionChanged)
				return
			}
			if mode == "cancel_before_issue" {
				canceled, err := repo.CancelOriginalBeforeDispatch(ctx, task.ID, task.Revision)
				require.NoError(t, err)
				require.Equal(t, "canceled", canceled.State)
				_, err = retained.IssueRetainedDispatch(ctx, task, 7, now, nil)
				require.ErrorIs(t, err, model.ErrVersionChanged)
				return
			}
			foreign := retained.WithRetainedStore(RetainedStore{Scope: producer, Source: uuid.NewString()})
			_, err = foreign.IssueRetainedDispatch(ctx, task, 7, now, nil)
			require.ErrorIs(t, err, model.ErrVersionChanged)
			_, err = retained.IssueRetainedDispatch(ctx, task, 8, now, nil)
			require.ErrorIs(t, err, model.ErrVersionChanged)
			issued, err := retained.IssueRetainedDispatch(ctx, task, 7, now, nil)
			require.NoError(t, err)
			require.Equal(t, "verifying", issued.State)
			require.Equal(t, task.Apply, issued.Apply)
			_, err = retained.IssueRetainedDispatch(ctx, issued, 7, now, nil)
			require.ErrorIs(t, err, model.ErrVersionChanged)
			waiting, err := retained.RetainedDueTasks(ctx, now.Add(time.Second), 1, map[model.MountID]RetainedWork{producer.MountID: {Store: store}})
			require.NoError(t, err)
			require.Len(t, waiting, 1)
			require.Equal(t, issued.ID, waiting[0].ID)
		})
	}
}
