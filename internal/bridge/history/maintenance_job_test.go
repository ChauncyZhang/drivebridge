package history_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceBuildContinuesOriginalCandidateAfterReopen(t *testing.T) {
	ctx := context.Background()
	s, opt, entry := fixture(t)
	for _, body := range []string{"first", "second", "third", "fourth", "fifth"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
	}
	r, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	versions, err := r.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, versions.Versions, 5)
	require.NoError(t, r.Pin(ctx, versions.Versions[4].ID, true))
	require.NoError(t, r.Pin(ctx, versions.Versions[3].ID, true))
	source, acknowledged, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), Keep: 30 * 24 * time.Hour, MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: acknowledged}}

	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.NotEmpty(t, job.ID)
	require.NotEmpty(t, job.SourceHead)
	require.Equal(t, 3, job.PlannedVersions)
	require.Zero(t, job.CompletedVersions)
	one := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 1 << 20}
	first, err := r.StepMaintenance(ctx, job, one)
	require.NoError(t, err)
	require.Equal(t, 1, first.CompletedVersions)
	require.NotEmpty(t, first.CandidateHead)
	require.Equal(t, job.CandidateEpoch, first.CandidateEpoch)

	// A bounded step ends without owning the history writer. Archive new data
	// into the original repository before resuming the same candidate.
	_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("newer archived while building"))
	require.NoError(t, err)
	result, err := r.Ingest(ctx, s)
	require.NoError(t, err)
	require.Positive(t, result.Archived)

	reopened, err := history.Open(ctx, opt)
	require.NoError(t, err)
	resumed, err := reopened.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, first, resumed)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = reopened.StepMaintenance(canceled, job, one)
	require.ErrorIs(t, err, context.Canceled)
	second, err := reopened.StepMaintenance(ctx, job, one)
	require.NoError(t, err)
	require.Equal(t, 2, second.CompletedVersions)
	require.NotEqual(t, first.CandidateHead, second.CandidateHead)
	require.Equal(t, job.SourceHead, second.SourceHead)
	require.Equal(t, job.CandidateEpoch, second.CandidateEpoch)

	third, err := reopened.StepMaintenance(ctx, job, one)
	require.NoError(t, err)
	require.Equal(t, 3, third.CompletedVersions)
	require.Equal(t, "catching_up", third.Phase)

	// A copied candidate cannot expire anything or hide newly archived data.
	current, err := reopened.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, current.Versions, 6)
	latest, err := reopened.Read(ctx, current.Versions[0].ID, "local")
	require.NoError(t, err)
	require.Equal(t, "newer archived while building", string(latest))
	require.FileExists(t, filepath.Join(opt.Dir, filepath.FromSlash(job.CandidateEpoch), "HEAD"))
}

func TestMaintenanceRefusesUnrelatedCandidateHead(t *testing.T) {
	ctx := context.Background()
	s, opt, entry := fixture(t)
	for _, body := range []string{"one", "two", "three"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
	}
	r, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	source, acknowledged, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	job, err := r.StartMaintenance(ctx, history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: acknowledged}})
	require.NoError(t, err)
	candidate := filepath.Join(opt.Dir, filepath.FromSlash(job.CandidateEpoch))
	require.NoError(t, os.MkdirAll(filepath.Join(candidate, "refs/heads"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(candidate, "refs/heads/history"), []byte(job.SourceHead+"\n"), 0600))
	_, err = r.StepMaintenance(ctx, job, history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 1 << 20})
	require.True(t, errors.Is(err, history.ErrIntegrity), "an unowned ref never advances a checkpoint: %v", err)
	active, err := r.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, active.Versions, 3)
}
