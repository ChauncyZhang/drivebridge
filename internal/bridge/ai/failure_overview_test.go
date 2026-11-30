package ai

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestFailureOverviewUsesOnlyCurrentOwnedModelWait(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	scope.Accounts = nil
	r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model = "diagnose", "https://example.invalid/responses", "fixture"
	probe, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
	require.NoError(t, err)
	epoch := ModelConfigurationEpoch(s)
	condition := ResumeCondition{Event: "model_configuration_changed", Epoch: epoch}
	probe = waitTask(probe, WaitAIConfiguration, condition, time.Now())
	_, err = r.SaveTask(ctx, probe)
	require.NoError(t, err)
	overview, err := r.FailureOverview(ctx, nil, scope.ConfigID, epoch, 100)
	require.NoError(t, err)
	require.Len(t, overview.ActionableWaits, 1)
	group := overview.ActionableWaits[0]
	require.Equal(t, WaitAIConfiguration, group.Reason)
	require.Equal(t, 1, group.Count)
	require.Len(t, overview.Tasks, 1)
	require.Equal(t, probe.ID, overview.Tasks[0].ID)
	require.Equal(t, group.ID, overview.Tasks[0].ActionableGroup)
	for _, request := range []struct{ config, modelEpoch string }{{"foreign-config", epoch}, {scope.ConfigID, "different-model"}, {scope.ConfigID, ""}} {
		view, err := r.FailureOverview(ctx, nil, request.config, request.modelEpoch, 100)
		require.NoError(t, err)
		require.Empty(t, view.ActionableWaits)
	}
	_, err = r.Cancel(ctx, probe.ID)
	require.NoError(t, err)
	overview, err = r.FailureOverview(ctx, nil, scope.ConfigID, epoch, 100)
	require.NoError(t, err)
	require.Empty(t, overview.ActionableWaits)
	legacy, err := OpenRepository(filepath.Join(root, "legacy-ai"))
	require.NoError(t, err)
	defer legacy.Close()
	unowned, err := legacy.Enqueue(ctx, model.AITarget{DiagnosticCycle: "probe:legacy-unowned"}, "probe", "fixture")
	require.NoError(t, err)
	unowned = waitTask(unowned, WaitAIConfiguration, condition, time.Now())
	_, err = legacy.SaveTask(ctx, unowned)
	require.NoError(t, err)
	overview, err = legacy.FailureOverview(ctx, nil, scope.ConfigID, epoch, 100)
	require.NoError(t, err)
	require.Empty(t, overview.ActionableWaits)
	require.Len(t, overview.Tasks, 1)
	require.Empty(t, overview.Tasks[0].ActionableGroup)
}

func TestActionableCredentialWaitUsesNewestBoundFailure(t *testing.T) {
	now := time.Now()
	expected := model.AIExpected{InputHash: "original-capture"}
	task := Task{
		Wait:    &WaitState{Reason: WaitCredentials, Expected: expected, Since: now},
		Capture: &model.AICapture{Expected: expected, Failure: model.OnlineFailure{Cause: "auth_required", At: now.Add(-time.Second)}},
	}
	current := model.OnlineFailure{Cause: "service_unavailable", At: now.Add(-2 * time.Second)}
	require.True(t, failureCorroboratesAccountWait(task, current), "the live bound capture detected a newer authorization error")
	current.At = now
	require.False(t, failureCorroboratesAccountWait(task, current), "newer durable service evidence supersedes old login advice")
	current.At = now.Add(-2 * time.Second)
	task.Capture.Expected.InputHash = "different-capture"
	require.False(t, failureCorroboratesAccountWait(task, current), "a detached capture cannot justify the prompt")
	current.Cause = "auth_required"
	require.True(t, failureCorroboratesAccountWait(task, current), "the current scoped producer still needs authorization")
}
