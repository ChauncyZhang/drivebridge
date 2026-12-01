package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestRetiredStoreCompletesProvenOriginalDirectoryTask(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "verified", true: "new_failure"}[stale], func(t *testing.T) {
			ctx := context.Background()
			m, owner := historyStoreOwner(t)
			s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
			require.NoError(t, err)
			defer s.Close()
			en, err := s.ObserveEntry(ctx, store.Observation{Remote: "verified-folder", Kind: model.KindFolder, Token: "folder-token"})
			require.NoError(t, err)
			failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "connection_error", Outcome: "not_dispatched", At: time.Now().UTC()}
			require.NoError(t, s.RecordDirectoryOnline(ctx, en, &failure))
			meta, err := s.Metadata(ctx, en.ID)
			require.NoError(t, err)
			target := model.AITarget{Type: "directory_entry", EntryID: en.ID, MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, DiagnosticCycle: meta.DirectoryOnline.CycleID}
			capture := model.AICapture{Expected: model.AIExpected{Target: target, Generation: en.Generation,
				IdentityDigest: retiredTestDigest([]any{owner.Scope, en.ID, en.Token, en.Remote}), InputHash: strings.Repeat("a", 64)},
				Kind: model.KindFolder, RecoveryDomain: "directory", Failure: failure}
			req := retiredTestRecovery(t, s, capture, "refresh_directory")
			require.NoError(t, s.AdoptDirectory(ctx, en, nil))
			require.NoError(t, s.RecordDirectoryOnline(ctx, en, nil))
			if stale {
				_, err := s.ResolveAIDirectoryRecovery(ctx, req.ActionID)
				require.NoError(t, err)
				failure.ID, failure.At = uuid.NewString(), time.Now().UTC()
				require.NoError(t, s.RecordDirectoryOnline(ctx, en, &failure))
			}
			require.NoError(t, s.Close())
			checkRetiredRecoveryTask(t, m, owner, capture, req, !stale)
		})
	}
}

func TestRetiredStoreCompletesOriginalJobOnlyWithIndependentConfirmation(t *testing.T) {
	for _, mode := range []string{"confirmed", "partial_then_confirmed", "partial_only"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, owner := historyStoreOwner(t)
			s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
			require.NoError(t, err)
			defer s.Close()
			en, err := s.ObserveEntry(ctx, store.Observation{Remote: "original.md", Kind: model.KindFile, Token: "file-token"})
			require.NoError(t, err)
			const body = "verified original bytes"
			en, job, err := s.Stage(ctx, en.ID, nil, strings.NewReader(body))
			require.NoError(t, err)
			confirm := func() {
				t.Helper()
				_, _, err := s.Prepare(ctx, job.ID)
				require.NoError(t, err)
				at := time.Now().UTC()
				sum := sha256.Sum256([]byte(body))
				snap, err := s.SaveFileSnapshot(ctx, en.Token, model.FileIdentity{Kind: model.FileIdentityObservation,
					ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: at, CompletedAt: at}, strings.NewReader(body))
				require.NoError(t, err)
				c, err := s.Confirm(ctx, job.ID, snap)
				require.NoError(t, err)
				_, err = s.CommitPublication(ctx, c)
				require.NoError(t, err)
			}
			if mode == "partial_only" {
				confirm()
			}
			target := model.AITarget{Type: "file_entry", EntryID: en.ID, MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, JobID: job.ID}
			capture := model.AICapture{Expected: model.AIExpected{Target: target, Generation: en.Generation,
				IdentityDigest: owner.Scope.IdentityHash, InputHash: strings.Repeat("b", 64)},
				Kind: en.Kind, RecoveryDomain: "file", Failure: model.OnlineFailure{Cause: "connection_error", Outcome: "not_dispatched"}}
			descriptor := "retry_not_dispatched"
			if mode != "confirmed" {
				descriptor = "observe_pending_operation"
			}
			req := retiredTestRecovery(t, s, capture, descriptor)
			if mode != "confirmed" {
				partial := model.AICompletedRecovery{ActionID: req.ActionID, DescriptorID: descriptor, DescriptorVersion: 1,
					Expected: req.Expected, BeforeEvidenceHash: req.Expected.InputHash, AfterEvidenceHash: retiredTestDigest("partial operation"),
					Outcome: "completed", CompletedAt: time.Now().UTC()}
				partial.VerificationHash = retiredTestDigest([]any{req.ActionHash, partial.BeforeEvidenceHash, partial.AfterEvidenceHash})
				require.NoError(t, s.FinishAIRecovery(ctx, req.ActionID, model.AIActionResult{ActionID: req.ActionID, Outcome: "completed"}, &partial))
			}
			if mode != "partial_only" {
				confirm()
			}
			require.NoError(t, s.Close())
			checkRetiredRecoveryTask(t, m, owner, capture, req, mode != "partial_only")
		})
	}
}

func retiredTestDigest(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func retiredTestRecovery(t *testing.T, s *store.Store, capture model.AICapture, descriptor string) model.AIRecoveryRequest {
	t.Helper()
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause,
		Action: model.AIRecoveryAction{DescriptorID: descriptor, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: capture.Expected.Target.EntryID}}}
	req.ActionHash = req.Digest()
	_, started, err := s.BeginAIRecovery(context.Background(), req)
	require.NoError(t, err)
	require.True(t, started)
	return req
}

func checkRetiredRecoveryTask(t *testing.T, m *Manager, owner ownership, capture model.AICapture, req model.AIRecoveryRequest, completed bool) {
	t.Helper()
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	legacy, err := ai.OpenRepository(root)
	require.NoError(t, err)
	defer legacy.Close()
	task, err := legacy.Enqueue(ctx, req.Expected.Target, req.FailureCause, req.Expected.InputHash)
	require.NoError(t, err)
	task.State, task.Capture, task.Recovery = "verifying_recovery", &capture, &req
	task, err = legacy.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	repo := offlineCoordinatedChargeRepository(t, m, root)
	defer repo.Close()
	stopAI, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
	require.NoError(t, err)
	defer stopAI()
	bound, err := m.bindAIHistoricalTarget(ctx, repo, task.ID, task.Revision, owner)
	require.NoError(t, err)
	require.NotEmpty(t, bound.TargetBinding)
	require.NoError(t, m.DeleteMount(ctx, owner.Scope.MountID))
	require.NoDirExists(t, owner.Root)
	err = m.reconcileAIHistoricalTargets(ctx, repo, root)
	after, readErr := repo.Task(ctx, task.ID)
	require.NoError(t, readErr)
	require.Equal(t, task.CycleID, after.CycleID)
	require.Equal(t, &req, after.Recovery)
	if !completed {
		require.ErrorIs(t, err, model.ErrUnknownResult)
		require.Equal(t, "verifying_recovery", after.State)
		require.Nil(t, after.CompletedRecovery)
		require.Nil(t, after.RecoveryCompletion)
		return
	}
	require.NoError(t, err)
	require.Equal(t, "completed", after.State)
	require.NotNil(t, after.CompletedRecovery)
	require.True(t, ai.RecoveryReceiptMatches(req, *after.CompletedRecovery))
	require.NotNil(t, after.RecoveryCompletion)
	require.True(t, ai.RetiredRecoveryCompletionMatches(req, *after.RecoveryCompletion))
}
