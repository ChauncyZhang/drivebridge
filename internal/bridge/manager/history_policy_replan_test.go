package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestHistoryCompactionReplansAfterRetentionSettingsChange(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	settings := model.DefaultHistoryPolicy()
	settings.MinimumVersions = 1
	require.NoError(t, m.SetHistoryPolicy(ctx, owner.Scope.ProfileID, settings))
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	spec, err := m.spec(ctx, owner.Scope.MountID)
	require.NoError(t, err)
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
	stop, err := m.serveWorker(w)
	require.NoError(t, err)
	defer stop()
	repo, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	entry, err := s.EnsureEntry(ctx, "draft.txt", model.KindFile)
	require.NoError(t, err)
	for _, body := range []string{"short-lived old draft", "latest draft"} {
		_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
	}
	_, err = repo.Ingest(ctx, s)
	require.NoError(t, err)
	saved, err := repo.List(ctx, history.Query{})
	require.NoError(t, err)
	source, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	plannedPolicy := history.RetentionPolicy{Now: time.Now().UTC().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: ack}}
	job, err := repo.StartMaintenance(ctx, plannedPolicy)
	require.NoError(t, err)
	require.Positive(t, job.ExpiredVersions)
	budget := history.MaintenanceBudget{MaxVersions: 4, MaxBytes: 1024}
	_, err = repo.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	ready, err := repo.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, "ready_to_verify", ready.Phase)
	catalogue := filepath.Join(filepath.Dir(filepath.Dir(owner.Root)), "history", string(owner.Scope.ProfileID), "active.json")
	before, err := os.ReadFile(catalogue)
	require.NoError(t, err)

	settings.MinimumVersions = 20
	require.NoError(t, m.SetHistoryPolicy(ctx, owner.Scope.ProfileID, settings))
	result, err := m.HistoryCompact(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	require.Equal(t, history.CompactResult{Retained: len(saved.Versions)}, result)
	after, err := os.ReadFile(catalogue)
	require.NoError(t, err)
	require.Equal(t, before, after)
	resume, err := repo.ResumeMaintenance(ctx, plannedPolicy)
	require.NoError(t, err)
	require.Empty(t, resume.ID)
	dir := filepath.Dir(catalogue)
	abandoned := filepath.Join(dir, "epochs", job.ID, "abandoned-job.json")
	require.NoFileExists(t, abandoned)
	candidate := filepath.Join(dir, filepath.FromSlash(job.CandidateEpoch))
	require.NoDirExists(t, candidate)
	preserved, err := repo.List(ctx, history.Query{})
	require.NoError(t, err)
	require.Equal(t, saved.Versions, preserved.Versions)
}
