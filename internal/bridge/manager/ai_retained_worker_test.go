package manager

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAIRetainedActiveWaitResumesWithOriginalLiveStore(t *testing.T) {
	for _, mode := range []string{"ready", "offline", "desktop_stopped", "folder_changed", "identity_changed", "previously_canceled", "source_replaced", "cooldown"} {
		t.Run(mode, func(t *testing.T) { assertRetainedActiveWait(t, mode) })
	}
}

func assertRetainedActiveWait(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m, mount, _, stopWorker := fixture(t, nil)
	factory := m.factory
	stores := make(chan *store.Store, 1)
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		sv, err := factory(ctx, spec)
		if err == nil {
			stores <- sv.store
		}
		return sv, err
	}
	_, err := m.Start(ctx, mount, true)
	require.NoError(t, err)
	s := <-stores
	e, err := s.ObserveEntry(ctx, store.Observation{Remote: "original-wait-target", Kind: model.KindFolder, Token: "controlled-original-token"})
	require.NoError(t, err)
	now := time.Now().UTC()
	failedAt := now.Add(-2 * time.Minute)
	if mode == "cooldown" {
		failedAt = now
	}
	require.NoError(t, s.RecordDirectoryOnline(ctx, e, &model.OnlineFailure{SchemaVersion: 1, ID: "original-failure", Cause: "api_error_unknown", Outcome: "not_dispatched", At: failedAt}))
	proof, err := s.HistoryProtection(ctx)
	require.NoError(t, err)
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	owner := ownershipFor(m.ConfigFile(), spec)
	original, err := m.aiRoot(ctx)
	require.NoError(t, err)
	root := newNativeRetainedReceiptRepository(t, ctx, m, original)
	defer root.Close()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model, settings.SecretRef = "auto", "https://example.invalid/v1/responses", "old", "local:fixture"
	settings.AllowedMounts = []model.MountID{mount}
	settingsFile := config.AISettingsPath(m.ConfigFile())
	settings, err = config.SaveAISettings(ctx, settingsFile, 0, settings)
	require.NoError(t, err)
	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	require.NoError(t, discoverAndObserveTestFailures(ctx, m, root, scope))
	tasks, err := root.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	originalTask := tasks[0]
	originalTask.State, originalTask.ResumeState, originalTask.LastError = "waiting_condition", "diagnosing", "unauthorized"
	originalTask.Wait = &ai.WaitState{Reason: ai.WaitAIConfiguration, TaskID: originalTask.ID, CycleID: originalTask.CycleID, OwnerKey: originalTask.OwnerKey, EpisodeID: originalTask.EpisodeID, Target: originalTask.Target, ResumeState: "diagnosing", Condition: ai.ResumeCondition{Event: "model_configuration_changed", Epoch: ai.ModelConfigurationEpoch(settings)}}
	originalTask, err = root.SaveTask(ctx, originalTask)
	require.NoError(t, err)
	if mode == "previously_canceled" {
		originalTask, err = root.Cancel(ctx, originalTask.ID)
		require.NoError(t, err)
	}
	require.NoError(t, root.Close())

	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-wait-owner")
		return nil
	}))
	currentRoot, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NotEqual(t, original, currentRoot)
	current := newNativeRetainedReceiptRepository(t, ctx, m, currentRoot)
	defer current.Close()
	stopAI, err := m.serveAI(ctx, currentRoot, current, nil, &ai.Runner{Repository: current})
	require.NoError(t, err)
	defer stopAI()

	// The original Store and worker still exclusively own the exact live target.
	verified, err := m.resolveAITargetOwner(ctx, owner, model.AITargetOwnershipRequest{
		Owner:  historyOwnerSnapshotRequest(owner, uuid.NewString(), proof.Source),
		Target: originalTask.Target,
	})
	require.NoError(t, err)
	require.False(t, verified.Offline)
	require.NotEmpty(t, verified.WorkerInstance)
	require.True(t, workerInstanceRunning(owner.Root, verified.WorkerInstance))

	// The retained producer must never claim an unrelated, newly seen fault.
	unrelated, err := s.ObserveEntry(ctx, store.Observation{Remote: "different-target", Kind: model.KindFolder, Token: "different-token"})
	require.NoError(t, err)
	require.NoError(t, s.RecordDirectoryOnline(ctx, unrelated, &model.OnlineFailure{SchemaVersion: 1, ID: "unrelated-failure", Cause: "api_error_unknown", Outcome: "not_dispatched", At: now.Add(-2 * time.Minute)}))
	want := "waiting_condition"
	switch mode {
	case "ready":
		want = "queued"
	case "offline":
		stopWorker()
		require.Eventually(t, func() bool { return !workerInstanceRunning(owner.Root, verified.WorkerInstance) }, 5*time.Second, 20*time.Millisecond)
	case "desktop_stopped":
		require.NoError(t, m.writeDesktopState(&desktopState{SchemaVersion: 1, ConfigFile: m.ConfigFile(), Desired: map[model.MountID]bool{mount: false}}))
	case "folder_changed":
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.Remotes[0].FolderToken = "a-different-folder"
			return nil
		}))
	case "identity_changed":
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.Profiles[0].IdentityHash = strings.Repeat("b", 64)
			return nil
		}))
	case "previously_canceled":
		want = "canceled"
	case "source_replaced":
		// Same EntryID and account, but a new producer episode replaces the old fault.
		require.NoError(t, s.RecordDirectoryOnline(ctx, e, nil))
		require.NoError(t, s.RecordDirectoryOnline(ctx, e, &model.OnlineFailure{SchemaVersion: 1, ID: "replacement-failure", Cause: "connection_error", Outcome: "not_dispatched", At: now.Add(-2 * time.Minute)}))
		want = "waiting_recheck"
	}

	settings.Model = "corrected"
	_, err = config.SaveAISettings(ctx, settingsFile, settings.Revision, settings)
	require.NoError(t, err)
	var rootCursor string
	require.NoError(t, m.reconcileRetainedHistoricalAI(ctx, currentRoot, &rootCursor))
	old := offlineCoordinatedChargeRepository(t, m, original)
	defer old.Close()
	got, err := old.Task(ctx, originalTask.ID)
	require.NoError(t, err)
	require.Equal(t, want, got.State)
	retainedTasks, err := old.Tasks(ctx)
	require.NoError(t, err)
	require.Len(t, retainedTasks, 1, "the retained intake cannot create a task for a newly observed failure")
	require.Equal(t, originalTask.CycleID, got.CycleID)
	_, err = current.Task(ctx, originalTask.ID)
	require.ErrorIs(t, err, ai.ErrNotFound)
}
