package manager

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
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

func TestManualHistoryCompactionWaitsForOriginalOwners(t *testing.T) {
	for _, available := range []bool{true, false} {
		name := "offline_proof_available"
		if !available {
			name = "historical_store_owned_without_snapshot"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			m, current := historyStoreOwner(t)
			historical := current
			historical.Scope.MountID = model.MountID(uuid.NewString())
			historical.Root = filepath.Join(filepath.Dir(current.Root), string(historical.Scope.MountID))
			historical.VFSRoot = filepath.Join(historical.Root, "vfs")
			repo, err := m.historyRepository(ctx, current.Scope.ProfileID)
			require.NoError(t, err)
			for _, owner := range []ownership{current, historical} {
				s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				entry, err := s.EnsureEntry(ctx, "protected.md", model.KindFile)
				require.NoError(t, err)
				_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader(owner.Root))
				require.NoError(t, err)
				_, err = repo.Ingest(ctx, s)
				require.NoError(t, err)
				if owner == current || available {
					require.NoError(t, s.Close())
				}
			}
			info, err := repo.List(ctx, history.Query{})
			require.NoError(t, err)
			require.NotEmpty(t, info.Versions)
			catalogue := filepath.Join(filepath.Dir(filepath.Dir(current.Root)), "history", string(current.Scope.ProfileID), "active.json")
			before, err := os.ReadFile(catalogue)
			require.NoError(t, err)
			result, err := m.HistoryCompact(ctx, current.Scope.ProfileID)
			if !available {
				require.ErrorIs(t, err, ErrHistoryProtectionSnapshot)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, result.Epoch)
			after, err := os.ReadFile(catalogue)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestHistoryMaintenanceReadyCandidateCatchesNewSourceTip(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	settings := model.DefaultHistoryPolicy()
	settings.MinimumVersions = 1
	require.NoError(t, m.SetHistoryPolicy(ctx, owner.Scope.ProfileID, settings))
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	repo, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	entry, err := s.EnsureEntry(ctx, "draft.txt", model.KindFile)
	require.NoError(t, err)
	archive := func(body string) {
		t.Helper()
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
		result, err := repo.Ingest(ctx, s)
		require.NoError(t, err)
		require.Positive(t, result.Archived)
	}
	archive("initial old version")
	archive("current version at planning")
	source, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().UTC().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: ack}}
	job, err := repo.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	budget := history.MaintenanceBudget{MaxVersions: 4, MaxBytes: 1024}
	_, err = repo.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	ready, err := repo.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, "ready_to_verify", ready.Phase)
	archive("arrived while candidate was ready")
	spec, err := m.spec(ctx, owner.Scope.MountID)
	require.NoError(t, err)
	w := worker{manager: m, spec: spec}
	message, working := w.maintainHistory(ctx)
	require.Empty(t, message)
	require.True(t, working)
	updated, err := repo.ResumeMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, job.ID, updated.ID)
	require.Equal(t, job.CandidateEpoch, updated.CandidateEpoch)
	require.Equal(t, 1, updated.TailVersions)
	require.NotEqual(t, ready.CandidateHead, updated.CandidateHead)
	require.Equal(t, "catching_up", updated.Phase)
	path := filepath.Join(filepath.Dir(filepath.Dir(owner.Root)), "history", string(owner.Scope.ProfileID), "maintenance.json")
	record, err := os.ReadFile(path)
	require.NoError(t, err)
	var state struct {
		Working bool `json:"working"`
	}
	require.NoError(t, json.Unmarshal(record, &state))
	require.True(t, state.Working)
	archive("next version before daily timer")
	reopenedWorker := worker{manager: m, spec: spec}
	message, working = reopenedWorker.maintainHistory(ctx)
	require.Empty(t, message)
	require.True(t, working)
	updated, err = repo.ResumeMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, job.ID, updated.ID)
	require.Equal(t, 2, updated.TailVersions)
}

func TestManualHistoryCompactionWithNoPreviousStore(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	got, err := m.HistoryCompact(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	require.Equal(t, history.CompactResult{}, got)
	require.NoDirExists(t, owner.Root)
}

func TestManualHistoryCompactionCompletesWithoutSwitchWhenFreshProtectionCoversAll(t *testing.T) {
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

	result, err := m.HistoryCompact(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	require.Equal(t, history.CompactResult{Retained: len(saved.Versions)}, result)
	after, err := os.ReadFile(catalogue)
	require.NoError(t, err)
	require.Equal(t, before, after)
	resume, err := repo.ResumeMaintenance(ctx, plannedPolicy)
	require.NoError(t, err)
	require.Empty(t, resume.ID)
	preserved, err := repo.List(ctx, history.Query{})
	require.NoError(t, err)
	require.Equal(t, saved.Versions, preserved.Versions)
}

func TestManualHistoryCompactionReclaimsUsingAuthenticatedWorker(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	spec, err := m.spec(ctx, owner.Scope.MountID)
	require.NoError(t, err)
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
	stop, err := m.serveWorker(w)
	require.NoError(t, err)
	defer stop()
	r, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	entry, err := s.EnsureEntry(ctx, "document.txt", model.KindFile)
	require.NoError(t, err)
	_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("original archived content"))
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	historyDir := filepath.Join(filepath.Dir(filepath.Dir(owner.Root)), "history", string(owner.Scope.ProfileID))
	index := filepath.Join(historyDir, "active.json")
	raw, err := os.ReadFile(index)
	require.NoError(t, err)
	var catalogue map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &catalogue))
	var epoch string
	require.NoError(t, json.Unmarshal(catalogue["active"], &epoch))
	previous := filepath.ToSlash(filepath.Join("epochs", uuid.NewString(), "history.git"))
	retired := filepath.Join(historyDir, filepath.FromSlash(previous))
	require.NoError(t, os.MkdirAll(filepath.Dir(retired), 0700))
	git := m.options.GitExecutable
	if git == "" {
		git, err = exec.LookPath("git")
		require.NoError(t, err)
	}
	command := exec.CommandContext(ctx, git, "clone", "--quiet", "--bare", "--no-hardlinks", filepath.Join(historyDir, filepath.FromSlash(epoch)), retired)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	catalogue["previous"], err = json.Marshal([]struct {
		Git   string    `json:"git"`
		After time.Time `json:"after"`
	}{{previous, time.Now().Add(-time.Hour)}})
	require.NoError(t, err)
	withRetired, err := json.Marshal(catalogue)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(index, withRetired, 0600))
	keeping, err := r.List(ctx, history.Query{})
	require.NoError(t, err)
	result, err := m.HistoryCompact(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	require.Equal(t, history.CompactResult{Retained: len(keeping.Versions)}, result)
	require.NoDirExists(t, retired)
	require.NoFileExists(t, filepath.Join(historyDir, "retire-job.json"))
	require.DirExists(t, filepath.Join(historyDir, filepath.FromSlash(epoch)))
	kept, err := r.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, kept.Versions, 1)
	body, err := r.Read(ctx, kept.Versions[0].ID, "local")
	require.NoError(t, err)
	require.Equal(t, "original archived content", string(body))
}

func TestHistoryMaintenanceReportsConfiguredProtectedBudgetThroughNormalRuntime(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	settings := model.DefaultHistoryPolicy()
	settings.MaxBytes = 1 << 20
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
	entry, err := s.EnsureEntry(ctx, "pinned-original.txt", model.KindFile)
	require.NoError(t, err)
	body := strings.Repeat("p", (1<<20)+73)
	_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
	require.NoError(t, err)
	_, err = repo.Ingest(ctx, s)
	require.NoError(t, err)
	versions, err := repo.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)

	result, err := m.HistoryCompact(ctx, owner.Scope.ProfileID)
	require.ErrorIs(t, err, history.ErrMaintenanceProtectedBudget)
	require.Empty(t, result.Epoch)
	public := ErrorInfo(err)
	require.Equal(t, "over_budget_protected", public.Code)
	require.False(t, public.Retryable)
	require.Contains(t, public.Message, "受保护")
	message, working := w.maintainHistory(ctx)
	require.Equal(t, "over_budget_protected", message)
	require.False(t, working)
	require.Equal(t, uint64(len(body)), w.historyState.MaintenanceStorage.ProtectedBytes)
	require.Equal(t, uint64(settings.MaxBytes), w.historyState.MaintenanceStorage.BudgetBytes)
	restarted := &worker{manager: m, spec: spec}
	message, _ = restarted.maintainHistory(ctx)
	require.Equal(t, "over_budget_protected", message)
	require.Equal(t, w.historyState.MaintenanceStorage, restarted.historyState.MaintenanceStorage)

	settings.MaxBytes = 2 << 20
	require.NoError(t, m.SetHistoryPolicy(ctx, owner.Scope.ProfileID, settings))
	message, _ = restarted.maintainHistory(ctx)
	require.Empty(t, message)
	require.Equal(t, uint64(settings.MaxBytes), restarted.historyState.MaintenanceStorage.BudgetBytes)
	read, err := repo.Read(ctx, versions.Versions[0].ID, "local")
	require.NoError(t, err)
	require.Equal(t, body, string(read))
}
