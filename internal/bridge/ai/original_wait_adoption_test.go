package ai

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestNativeWaitReadmitsOriginalAfterConditionRecovers(t *testing.T) {
	for _, mode := range []string{"model_configuration", "credentials", "cycle_exhausted", "daily_boundary", "replaced_source", "replaced_job", "pending_recovery", "canceled", "foreign_scope"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			root := pipelineDir(t)
			dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
			scope := repositoryProtectionScope()
			producer := FailureScope{ConfigID: scope.ConfigID, MountID: model.MountID(uuid.NewString()),
				ProfileID: scope.Accounts[0].ProfileID, IdentityHash: scope.Accounts[0].IdentityHash}
			if mode == "foreign_scope" {
				producer.IdentityHash = "previous-account-identity"
			}
			limits := config.DefaultAISettings().Budgets
			limits.QueueSize = 1
			if mode == "cycle_exhausted" {
				limits.CycleCalls = 1
			}
			if mode == "daily_boundary" {
				limits.DailyCalls = 1
			}

			legacy, err := OpenRepository(dir)
			require.NoError(t, err)
			t.Cleanup(func() { _ = legacy.Close() })
			page := intakeFixturePage(producer, 1)
			_, err = legacy.AcceptFailurePage(ctx, producer, page, 1)
			require.NoError(t, err)
			task := intakeTask(t, legacy, "entry-1")
			finishFixtureCalls(t, legacy, task, 1, limits, now)
			task.State = "diagnosing"
			task.Capture = &model.AICapture{Expected: model.AIExpected{Target: task.Target, Generation: task.OriginalFailure.Generation}}
			if mode == "pending_recovery" {
				task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected}
			}
			reason := WaitAIConfiguration
			condition := ResumeCondition{Event: "model_configuration_changed", Epoch: "prior-configuration"}
			event := WakeEvent{Scope: producer, Kind: condition.Event, Epoch: "corrected-configuration",
				Mode: "auto", MountRunning: true, ModelConfigured: true, Budgets: limits}
			if mode == "credentials" {
				reason = WaitCredentials
				condition = ResumeCondition{Event: "capture_changed", Epoch: "prior-capture", CredentialEpoch: "prior-credentials"}
				event.Kind, event.Epoch, event.CredentialEpoch = "credentials_changed", "current-capture", "current-credentials"
			}
			task = saveWaitingFixture(t, legacy, task, reason, condition, now)
			if mode == "canceled" {
				task, err = legacy.Cancel(ctx, task.ID)
				require.NoError(t, err)
			}
			bootstrap := RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
			header, err := legacy.RepositoryBootstrap(ctx, bootstrap)
			require.NoError(t, err)
			require.NoError(t, legacy.Close())
			repo, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &header, ChargeInstallation: uuid.NewString()})
			if mode == "foreign_scope" {
				require.ErrorIs(t, err, model.ErrIdentityChanged, "an old account cannot be adopted as the current account")
				return
			}
			require.NoError(t, err)
			defer repo.Close()

			require.NoError(t, repo.NoteFailureScan(ctx, producer, "waiting_worker", "worker_unavailable"))
			ids, err := repo.WakeEligible(ctx, event, now)
			require.NoError(t, err)
			require.Empty(t, ids, "a recovered condition without current intake cannot authorize the task")

			current := page
			current.After, current.Items = page.Next, nil
			if mode == "replaced_source" || mode == "replaced_job" {
				changed := page.Items[0]
				changed.Seq = page.Next + 1
				if mode == "replaced_source" {
					changed.Generation, changed.SourceBinding = changed.Generation+1, "replacement-binding"
				} else {
					changed.Target.JobID = "replacement-job"
				}
				current.Next, current.Through, current.Items = changed.Seq, changed.Seq, []model.AIFailure{changed}
			}
			_, err = repo.AcceptFailurePage(ctx, producer, current, 0)
			require.NoError(t, err)

			capacityTarget := task.Target
			capacityTarget.EntryID = "active-capacity"
			active, err := repo.EnqueueWithLimit(ctx, capacityTarget, "format", "other-input", limits.QueueSize)
			require.NoError(t, err)
			ids, err = repo.WakeEligible(ctx, event, now)
			require.NoError(t, err)
			require.Empty(t, ids, "normal active work consumes the same slot")
			_, err = repo.Cancel(ctx, active.ID)
			require.NoError(t, err)

			for _, mode := range []string{"off", "stopped", "unchanged"} {
				invalid := event
				switch mode {
				case "off":
					invalid.Mode = "off"
				case "stopped":
					invalid.MountRunning = false
				case "unchanged":
					invalid.Epoch, invalid.CredentialEpoch = condition.Epoch, condition.CredentialEpoch
				}
				ids, err := repo.WakeEligible(ctx, invalid, now)
				require.NoError(t, err)
				require.Empty(t, ids, mode)
			}
			ids, err = repo.WakeEligible(ctx, event, now)
			require.NoError(t, err)
			after, err := repo.Task(ctx, task.ID)
			require.NoError(t, err)
			due, err := repo.DueTasks(ctx, now.Add(time.Second), 10)
			require.NoError(t, err)
			switch mode {
			case "cycle_exhausted":
				require.Empty(t, ids)
				require.Empty(t, due)
				require.NotNil(t, after.BudgetStop)
				require.Equal(t, WaitCycleBudget, after.Wait.Reason)
				require.EqualValues(t, 1, after.BudgetStop.Used)
			case "daily_boundary":
				require.Empty(t, ids)
				require.Empty(t, due)
				require.NotNil(t, after.Wait)
				require.Equal(t, WaitDailyBudget, after.Wait.Reason)
				boundary := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
				require.Equal(t, boundary, after.Wait.Condition.NotBefore)
				event.Kind = "day_boundary"
				early, err := repo.WakeEligible(ctx, event, boundary.Add(-time.Nanosecond))
				require.NoError(t, err)
				require.Empty(t, early)
				onTime, err := repo.WakeEligible(ctx, event, boundary)
				require.NoError(t, err)
				require.Equal(t, []string{task.ID}, onTime)
				after, err = repo.Task(ctx, task.ID)
				require.NoError(t, err)
				require.Equal(t, "queued", after.State)
				require.Len(t, after.WaitHistory, 2)
				newDay, err := repo.BudgetUsage(ctx, limits.DailyCalls, boundary)
				require.NoError(t, err)
				require.Zero(t, newDay.Used, "crossing the day boundary does not itself charge the model")
			case "replaced_source", "replaced_job", "pending_recovery", "canceled":
				require.Empty(t, ids)
				require.Empty(t, due)
				require.Equal(t, task, after)
			default:
				require.Equal(t, []string{task.ID}, ids)
				require.Len(t, due, 1)
				require.Equal(t, task.ID, due[0].ID)
				require.Equal(t, "queued", after.State)
				require.Nil(t, after.Capture)
				require.Nil(t, after.Wait)
				require.Len(t, after.WaitHistory, 1)
				require.Equal(t, task.Wait.Condition, after.WaitHistory[0].Condition)
			}
			require.Equal(t, task.CycleID, after.CycleID)
			require.Equal(t, task.OwnerKey, after.OwnerKey)
			require.Equal(t, task.EpisodeID, after.EpisodeID)
			require.Equal(t, task.OriginalFailure, after.OriginalFailure)
			usage, err := repo.BudgetUsage(ctx, limits.DailyCalls, now)
			require.NoError(t, err)
			require.Equal(t, 1, usage.Used)
		})
	}
}
