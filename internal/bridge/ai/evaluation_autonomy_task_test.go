package ai

import (
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationLookupUsesTheOriginalIntakeBeyondRecentTasks(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer r.Close()
	scope := FailureScope{ConfigID: "test-config", MountID: "test-mount", ProfileID: "test-profile", IdentityHash: "account"}
	page := intakeFixturePage(scope, 126)
	source := page.Items[0]
	missing, err := r.OriginalEvaluationTask(ctx, scope, source)
	require.NoError(t, err)
	require.Nil(t, missing)
	_, err = r.AcceptFailurePage(ctx, scope, page, 0)
	require.NoError(t, err)
	before, err := r.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, before, 126)
	s := config.DefaultAISettings()
	initial, err := r.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
	require.NoError(t, err)
	a, err := r.OriginalEvaluationTask(ctx, scope, source)
	require.NoError(t, err)
	require.NotNil(t, a)
	require.Equal(t, "waiting_slot", a.State)
	require.Equal(t, source.Target, a.Target)
	require.Equal(t, source.EpisodeID, a.EpisodeID)
	replayed := source
	replayed.Seq = 127
	_, err = r.AcceptFailurePage(ctx, scope, model.AIFailurePage{SchemaVersion: 1, MountID: scope.MountID, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash,
		After: 126, Through: 127, Next: 127, Done: true, Removed: []model.AIFailure{replayed}}, 0)
	require.NoError(t, err)
	inactive, err := r.OriginalEvaluationTask(ctx, scope, replayed)
	require.NoError(t, err)
	require.Equal(t, a.ID, inactive.ID)
	require.Equal(t, a.CycleID, inactive.CycleID)
	require.Equal(t, "waiting_recheck", inactive.State)
	bad := replayed
	bad.EvidenceHash = "replacement"
	_, err = r.OriginalEvaluationTask(ctx, scope, bad)
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	all, err := r.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, all, 126)
	after, err := r.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
	require.NoError(t, err)
	require.Equal(t, initial, after)
}
