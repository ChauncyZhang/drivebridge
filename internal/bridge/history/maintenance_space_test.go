package history_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestHistoryMaintenanceSpaceUsesActualProtectedContentAndResumes(t *testing.T) {
	ctx := context.Background()
	s, opt, entry := fixture(t)
	body := strings.Repeat("unique protected body\n", 5000)
	for _, content := range []string{"expired original", body} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(content))
		require.NoError(t, err)
	}
	copy, err := s.EnsureEntry(ctx, "second.md", model.KindFile)
	require.NoError(t, err)
	_, _, err = s.Stage(ctx, copy.ID, nil, strings.NewReader(body))
	require.NoError(t, err)
	available := uint64(8 << 30)
	opt.AvailableSpace = func(string) (uint64, error) { return available, nil }
	r, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	before, err := r.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, before.Versions, 3)
	source, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(65 * 24 * time.Hour), MinimumVersions: 1,
		MaxBytes: int64(len(body) - 1), Acknowledged: map[string]uint64{source: ack}}
	_, err = r.StartMaintenance(ctx, policy)
	require.ErrorIs(t, err, history.ErrMaintenanceProtectedBudget)
	var space *history.MaintenanceSpaceError
	require.ErrorAs(t, err, &space)
	require.Equal(t, uint64(len(body)), space.Storage.ProtectedBytes, "the same verified body is counted once across entries")
	require.Equal(t, uint64(len(body)+len("expired original")), space.Storage.LogicalBytes)
	require.Equal(t, uint64(len(body)-1), space.Storage.BudgetBytes)
	checkpoint := filepath.Join(opt.Dir, "compact-job.json")
	require.NoFileExists(t, checkpoint)

	policy.MaxBytes = int64(len(body))
	available = 1 << 30
	_, err = r.StartMaintenance(ctx, policy)
	require.ErrorIs(t, err, history.ErrMaintenanceLowSpace)
	require.ErrorAs(t, err, &space)
	require.Equal(t, available, space.Storage.AvailableBytes)
	require.Greater(t, space.Storage.RequiredFreeBytes, available)
	require.NoFileExists(t, checkpoint)
	unchanged, err := r.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Equal(t, before.Versions, unchanged.Versions)

	available = 8 << 30
	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.NotEmpty(t, job.ID)
	require.Equal(t, uint64(len(body)), job.Storage.ProtectedBytes)
	require.Equal(t, uint64(model.DefaultHistoryPolicy().MaxBytes), uint64(5<<30))
	budget := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 64 << 10}
	first, err := r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, budget.MaxBytes, first.CopiedBytesInVersion)
	available = 1 << 30
	_, err = r.StepMaintenance(ctx, job, budget)
	require.ErrorIs(t, err, history.ErrMaintenanceLowSpace)
	reopened, err := history.Open(ctx, opt)
	require.NoError(t, err)
	resumed, err := reopened.ResumeMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, first, resumed)
	available = 8 << 30
	next, err := reopened.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, 1, next.CompletedVersions)
	require.Equal(t, job.CandidateEpoch, next.CandidateEpoch)
	for i := 0; i < 8 && next.Phase != "ready_to_verify"; i++ {
		next, err = reopened.StepMaintenance(ctx, job, budget)
		require.NoError(t, err)
	}
	require.Equal(t, "ready_to_verify", next.Phase)
	catalogue := filepath.Join(opt.Dir, "active.json")
	saved, err := os.ReadFile(catalogue)
	require.NoError(t, err)
	_, err = reopened.PublishMaintenance(ctx, job, func(context.Context) (history.RetentionPolicy, error) {
		reduced := policy
		reduced.MaxBytes--
		return reduced, nil
	})
	require.ErrorIs(t, err, history.ErrMaintenanceProtectedBudget)
	after, err := os.ReadFile(catalogue)
	require.NoError(t, err)
	require.Equal(t, saved, after, "updated configured budget must be checked before publication")
}

func TestHistoryMaintenanceReservesSpaceForCompletedBlobBeforeGitImport(t *testing.T) {
	ctx := context.Background()
	s, opt, entry := fixture(t)
	const size = (5 << 20) + (256 << 10)
	for _, data := range []string{"short old body", strings.Repeat("b", size)} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(data))
		require.NoError(t, err)
	}
	available := uint64(8 << 30)
	opt.AvailableSpace = func(string) (uint64, error) { return available, nil }
	r, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	source, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: ack}}
	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	for _, n := range []uint64{4 << 20, 1 << 20} {
		_, err = r.StepMaintenance(ctx, job, history.MaintenanceBudget{MaxVersions: 1, MaxBytes: int64(n)})
		require.NoError(t, err)
	}
	available = (1 << 30) + (2 << 20)
	budget := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 256 << 10}
	waiting, err := r.StepMaintenance(ctx, job, budget)
	require.ErrorIs(t, err, history.ErrMaintenanceLowSpace)
	require.Equal(t, int64(size), waiting.CopiedBytesInVersion)
	require.Zero(t, waiting.CompletedVersions)
	r, err = history.Open(ctx, opt)
	require.NoError(t, err)
	current, err := r.ResumeMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, waiting, current)
	available = 8 << 30
	done, err := r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, 1, done.CompletedVersions)
	require.Zero(t, done.CopiedBytesInVersion)
}
