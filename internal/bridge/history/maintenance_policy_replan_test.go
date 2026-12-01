package history_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceReplansWithNewCandidateAndRejectsOldPointer(t *testing.T) {
	ctx := context.Background()
	s, opts, entry := fixture(t)
	for _, body := range []string{"first", "second", "third", "fourth", "fifth"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
	}
	r, err := history.Open(ctx, opts)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	sources, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1, Acknowledged: map[string]uint64{sources: ack}}
	first, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, 1, first.PlannedVersions)
	budget := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 1 << 20}
	_, err = r.StepMaintenance(ctx, first, budget)
	require.NoError(t, err)

	currentFile := filepath.Join(opts.Dir, "active.json")
	before, err := os.ReadFile(currentFile)
	require.NoError(t, err)
	policy.MinimumVersions = 2
	_, err = r.ResumeMaintenance(ctx, policy)
	require.ErrorIs(t, err, history.ErrMaintenancePolicyChanged)
	require.ErrorIs(t, err, history.ErrMaintenanceChanged)
	replacement, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, 2, replacement.PlannedVersions)
	require.NotEqual(t, first.ID, replacement.ID)
	require.NotEqual(t, first.PolicyHash, replacement.PolicyHash)
	require.Equal(t, first.SourceHead, replacement.SourceHead)
	require.Equal(t, first.SourceEpoch, replacement.SourceEpoch)
	got, err := os.ReadFile(currentFile)
	require.NoError(t, err)
	require.Equal(t, before, got)

	reopened, err := history.Open(ctx, opts)
	require.NoError(t, err)
	resumed, err := reopened.ResumeMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, replacement, resumed)
	_, err = reopened.StepMaintenance(ctx, first, budget)
	require.ErrorIs(t, err, history.ErrMaintenanceChanged)
	_, err = reopened.PublishMaintenance(ctx, first, func(context.Context) (history.RetentionPolicy, error) {
		t.Fatal("obsolete job requested new publish authority")
		return policy, nil
	})
	require.ErrorIs(t, err, history.ErrMaintenanceChanged)

	file := filepath.Join(opts.Dir, "epochs", first.ID, "abandoned-job.json")
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	var retired struct {
		Job      history.MaintenanceJob `json:"job"`
		PlanHash string                 `json:"plan_sha256"`
	}
	require.NoError(t, json.Unmarshal(raw, &retired))
	require.Equal(t, first.ID, retired.Job.ID)
	require.Equal(t, first.CandidateEpoch, retired.Job.CandidateEpoch)
	require.Len(t, retired.PlanHash, 64)
	original, err := reopened.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, original.Versions, 5)
}

func TestMaintenanceFreesObsoleteCandidateWhenNewPolicyCannotFit(t *testing.T) {
	ctx := context.Background()
	s, opts, entry := fixture(t)
	for _, body := range []string{"older one", "older two", "older three", "latest"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
	}
	var available uint64 = 16 << 30
	opts.AvailableSpace = func(string) (uint64, error) { return available, nil }
	r, err := history.Open(ctx, opts)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	source, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: ack}}
	first, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	_, err = r.StepMaintenance(ctx, first, history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 1 << 20})
	require.NoError(t, err)
	catalogue := filepath.Join(opts.Dir, "active.json")
	before, err := os.ReadFile(catalogue)
	require.NoError(t, err)
	available = 1
	policy.MinimumVersions = 2
	_, err = r.StartMaintenance(ctx, policy)
	require.ErrorIs(t, err, history.ErrMaintenanceLowSpace)
	removed, err := r.ReclaimAbandonedMaintenance(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, removed, "obsolete candidate must be reclaimable when space prevents new planning")
	require.NoDirExists(t, filepath.Join(opts.Dir, filepath.FromSlash(first.CandidateEpoch)))
	after, err := os.ReadFile(catalogue)
	require.NoError(t, err)
	require.Equal(t, before, after)
	available = 16 << 30
	newer, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, newer.ID)
	require.Equal(t, 2, newer.PlannedVersions)
}
