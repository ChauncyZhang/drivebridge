package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAIRunnerPublishesOnlyCurrentDraftAndBundle(t *testing.T) {
	for _, order := range []string{"draft_changed", "bundle_released", "bundle_corrupt", "publication_first"} {
		t.Run(order, func(t *testing.T) { testAICaptureArtifactPublication(t, order) })
	}
}

func testAICaptureArtifactPublication(t *testing.T, order string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: "capture-artifacts.md", Kind: model.KindDocx, Token: "original-artifact-target"})
	require.NoError(t, err)
	conflict := model.Conflict{ID: model.ConflictID(uuid.NewString()), EntryID: entry.ID, Generation: entry.Generation, Reason: "same_block"}
	require.NoError(t, s.SaveConflict(ctx, conflict))
	require.NoError(t, s.SaveDraft(ctx, conflict.ID, strings.NewReader("original draft")))
	conflicts, err := s.Conflicts(ctx)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	bundle, err := s.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	require.Equal(t, codec.Ref().ID, string(bundle))
	inputHash := strings.Repeat("a", 64)
	require.NoError(t, s.PinAIBundle(ctx, "capture:"+inputHash, codec.Ref()))

	spec, err := m.spec(ctx, owner.Scope.MountID)
	require.NoError(t, err)
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
	stop, err := m.serveWorker(w)
	require.NoError(t, err)
	defer stop()
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	r := offlineCoordinatedChargeRepository(t, m, root)
	defer r.Close()
	target := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID,
		EntryID: entry.ID, ConflictID: conflict.ID}
	task, err := r.Enqueue(ctx, target, "format", inputHash)
	require.NoError(t, err)
	capture := model.AICapture{Expected: model.AIExpected{Target: target, IdentityDigest: owner.Scope.IdentityHash,
		Generation: entry.Generation, DraftHash: string(conflicts[0].Draft), DraftEdited: true, Bundle: codec.Ref(), InputHash: inputHash}}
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
	verified := false
	runner := &ai.Runner{Repository: r, BindQueueObservation: m.bindAIWorkerObservation, WithQueueAdmission: m.aiRunnerQueueAdmission(r),
		VerifyCaptureReferences: func(inner context.Context, request model.AICaptureReferences) error {
			proof := m.verifyAICaptureReferences(inner, request)
			if order == "publication_first" {
				require.NoError(t, proof)
				independent, release := context.WithTimeout(context.Background(), 90*time.Millisecond)
				defer release()
				require.ErrorIs(t, s.SaveDraft(independent, conflict.ID, strings.NewReader("concurrent draft")), context.DeadlineExceeded)
				verified = true
			}
			return proof
		}, Process: func(inner context.Context, next ai.Task) (ai.Task, error) {
			switch order {
			case "draft_changed":
				require.NoError(t, s.SaveDraft(inner, conflict.ID, strings.NewReader("new draft of the same generation")))
			case "bundle_released":
				require.NoError(t, s.ReleaseAIBundle(inner, "capture:"+inputHash))
				body, err := s.ReadBlob(inner, bundle)
				require.NoError(t, err, "the bytes alone do not prove the original capture's bundle pin")
				require.NoError(t, body.Close())
			case "bundle_corrupt":
				path := filepath.Join(owner.Root, "blobs", string(bundle))
				require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("z", len(codec.Artifact()))), 0600))
			}
			next.Capture, next.State = &capture, "diagnosing"
			return next, nil
		}}
	require.NoError(t, runner.TickTask(ctx, task))
	current, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	if order == "publication_first" {
		require.True(t, verified, "draft and bundle publication must invoke the original Worker even without a remote snapshot")
		require.Equal(t, &capture, current.Capture)
		require.Equal(t, "diagnosing", current.State)
		require.NoError(t, s.SaveDraft(ctx, conflict.ID, strings.NewReader("new edit after the capture commit")))
		return
	}
	require.Nil(t, current.Capture)
	require.Equal(t, task.State, current.State)
	require.Equal(t, task.CycleID, current.CycleID)
	require.Equal(t, "capture_references_unavailable", current.LastError)
	require.True(t, current.NextAt.After(time.Now()))
}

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
	verify := func(ctx context.Context, request model.AICaptureReferences) error {
		err := m.verifyAICaptureReferences(ctx, request)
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
		VerifyCaptureReferences: verify, Process: func(ctx context.Context, next ai.Task) (ai.Task, error) {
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
