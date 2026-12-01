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
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestRetiredStoreCompletesOriginalFileApplyFromArchivedReceipt(t *testing.T) {
	ctx := context.Background()
	m, owner := historyStoreOwner(t)
	stored, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer stored.Close()
	require.NoError(t, stored.EnsureAIUpgradeBackup(ctx))
	entry, err := stored.ObserveEntry(ctx, store.Observation{Remote: "original.md", Kind: model.KindFile, Token: "original-token"})
	require.NoError(t, err)
	entry, _, err = stored.Stage(ctx, entry.ID, nil, strings.NewReader("local change"))
	require.NoError(t, err)
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = stored.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	target := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: entry.ID}
	file := func(content string) model.Snapshot {
		t.Helper()
		sum := sha256.Sum256([]byte(content))
		now := time.Now().UTC()
		observed, err := stored.SaveFileSnapshot(ctx, entry.Token, model.FileIdentity{
			Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: now, CompletedAt: now,
		}, strings.NewReader(content))
		require.NoError(t, err)
		return observed
	}
	remote := file("observed remote")
	final := file("verified AI output")
	expected := model.AIExpected{Target: target, Generation: entry.Generation, IdentityDigest: owner.Scope.IdentityHash,
		InputHash: string(entry.Local), RemoteRevision: remote.ConflictVersion(), Bundle: codec.Ref(), PolicyRevision: 1}
	v := model.AIValidation{ID: uuid.NewString(), Valid: true, Desired: final.FileData, InputHash: expected.InputHash,
		CandidateHash: string(final.FileData), Expected: expected, ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, stored.SaveAIValidation(ctx, v))
	require.NoError(t, stored.SetAIPolicy(ctx, 1, true))
	apply := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: expected}
	receipt, err := stored.StageAI(ctx, model.AIStageRequest{Apply: apply, Remote: remote, Bundle: codec.Ref()})
	require.NoError(t, err)
	_, _, err = stored.Prepare(ctx, receipt.JobID)
	require.NoError(t, err)
	candidate, err := stored.Confirm(ctx, receipt.JobID, final)
	require.NoError(t, err)
	_, err = stored.CommitPublication(ctx, candidate)
	require.NoError(t, err)
	proof, err := stored.CompletedAIRepair(ctx, apply.RequestID)
	require.NoError(t, err)
	require.True(t, ai.ApplyCompletionMatches(apply, proof))

	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	original, err := ai.OpenRepository(root)
	require.NoError(t, err)
	task, err := original.Enqueue(ctx, target, "format", expected.InputHash)
	require.NoError(t, err)
	task.Apply, task.State = &apply, "verifying"
	task, err = original.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, original.Close())
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	repo := offlineCoordinatedChargeRepository(t, m, root)
	defer repo.Close()
	stopAI, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
	require.NoError(t, err)
	defer stopAI()

	require.NoError(t, stored.Close())
	bound, err := m.bindAIHistoricalTarget(ctx, repo, task.ID, task.Revision, owner)
	require.NoError(t, err)
	require.NotEmpty(t, bound.TargetBinding)
	require.NoError(t, m.DeleteMount(ctx, owner.Scope.MountID))
	require.NoDirExists(t, owner.Root)
	require.NoError(t, m.reconcileAIHistoricalTargets(ctx, repo, root))
	after, err := repo.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", after.State)
	require.Equal(t, task.CycleID, after.CycleID)
	require.Equal(t, &apply, after.Apply)
	require.Equal(t, &proof, after.Completed)
	require.Equal(t, &receipt, after.Receipt)
}
