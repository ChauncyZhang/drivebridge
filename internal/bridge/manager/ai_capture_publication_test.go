package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func TestAIRunnerDoesNotPublishCaptureAfterNativeCacheEviction(t *testing.T) {
	for _, order := range []string{"eviction_first", "publication_first", "worker_replaced"} {
		t.Run(order, func(t *testing.T) { testAICapturePublication(t, order) })
	}
}

func testAICapturePublication(t *testing.T, order string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: "captured.md", Kind: model.KindFile, Token: "controlled-file"})
	require.NoError(t, err)
	const content = "observed before eviction"
	sum := sha256.Sum256([]byte(content))
	now := time.Now().UTC()
	snapshot, err := s.SaveFileSnapshot(ctx, entry.Token, model.FileIdentity{Kind: model.FileIdentityObservation,
		ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: now, CompletedAt: now}, strings.NewReader(content))
	require.NoError(t, err)
	entry, err = s.AdoptFileSnapshot(ctx, entry.ID, entry.Generation, snapshot.ID)
	require.NoError(t, err)
	spec, err := m.spec(ctx, owner.Scope.MountID)
	require.NoError(t, err)
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
	stop, err := m.serveWorker(w)
	require.NoError(t, err)
	defer func() { stop() }()
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	r := offlineCoordinatedChargeRepository(t, m, root)
	defer r.Close()
	stopAI, err := m.serveAI(ctx, root, r, nil, &ai.Runner{Repository: r})
	require.NoError(t, err)
	defer stopAI()
	target := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: entry.ID}
	task, err := r.Enqueue(ctx, target, "format", "captured-input")
	require.NoError(t, err)
	capture := model.AICapture{RemoteSnapshot: snapshot.ID, Expected: model.AIExpected{Target: target, Generation: entry.Generation,
		IdentityDigest: owner.Scope.IdentityHash, RemoteRevision: snapshot.ConflictVersion()}}
	if order == "publication_first" {
		settings := config.DefaultAISettings()
		settings.Mode, settings.Endpoint, settings.Model = "diagnose", "https://example.invalid/v1/responses", "controlled"
		settings.AllowedMounts = []model.MountID{target.MountID}
		settings, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, settings)
		require.NoError(t, err)
		capture.Expected.PolicyRevision = settings.PolicyRevision
		task.State = "waiting_worker"
		task, err = r.SaveTask(ctx, task)
		require.NoError(t, err)
	}
	initial, err := m.prepareCleanCacheAdmission(ctx, spec)
	require.NoError(t, err)
	sweep := func(ctx context.Context, admission cleanCacheAdmission) (bodyCacheSweepResult, error) {
		return sweepCleanBodies(ctx, s, &sweepVFS{}, sweepPublisher, 0, 1, time.Now(), admission)
	}
	verify := func(ctx context.Context, request model.AICaptureSnapshot) error {
		err := m.verifyAICaptureSnapshot(ctx, request)
		if order == "publication_first" {
			require.NoError(t, err)
			independent, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
			defer cancel()
			_, blocked := sweep(independent, initial)
			require.ErrorIs(t, blocked, context.DeadlineExceeded, "cleanup must wait for the verified reference to commit")
		}
		return err
	}
	runner := &ai.Runner{Repository: r, BindQueueObservation: m.bindAIWorkerObservation, WithQueueAdmission: m.aiRunnerQueueAdmission(r),
		VerifyCaptureSnapshot: verify, Process: func(ctx context.Context, next ai.Task) (ai.Task, error) {
			_, err := s.Snapshot(ctx, capture.RemoteSnapshot)
			require.NoError(t, err)
			switch order {
			case "eviction_first":
				result, err := sweep(ctx, initial)
				require.NoError(t, err)
				require.Equal(t, 1, result.EvictedEntries)
				_, err = s.Snapshot(ctx, capture.RemoteSnapshot)
				require.ErrorIs(t, err, store.ErrNotFound)
			case "worker_replaced":
				stop()
				replacement := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
				stop, err = m.serveWorker(replacement)
				require.NoError(t, err)
			}
			next.Capture, next.State = &capture, "diagnosing"
			return next, nil
		}}
	require.NoError(t, runner.TickTask(ctx, task))
	current, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	if order == "publication_first" {
		require.Equal(t, &capture, current.Capture)
		require.Equal(t, "diagnosing", current.State)
		_, err := sweep(ctx, initial)
		require.ErrorIs(t, err, ErrHistoryProtectionSnapshot)
		fresh, err := m.prepareCleanCacheAdmission(ctx, spec)
		require.NoError(t, err)
		result, err := sweep(ctx, fresh)
		require.NoError(t, err)
		require.Zero(t, result.EvictedEntries)
		got, err := s.Snapshot(ctx, capture.RemoteSnapshot)
		require.NoError(t, err)
		require.Equal(t, snapshot.FileData, got.FileData)
		return
	}
	require.Nil(t, current.Capture)
	require.Equal(t, "queued", current.State)
	require.Equal(t, "capture_snapshot_unavailable", current.LastError)
	require.True(t, current.NextAt.After(time.Now()))
}
