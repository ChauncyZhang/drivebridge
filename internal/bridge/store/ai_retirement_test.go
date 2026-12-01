package store

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestAIRetirementResolvesOnlyPostAdmissionDirectoryEvidence(t *testing.T) {
	for _, mode := range []string{"verified", "stale", "canceled_after_verification"} {
		t.Run(mode, func(t *testing.T) {
			s, _, scope, _ := protectionFixture(t)
			entry, err := s.ObserveEntry(ctx, Observation{Remote: "controlled-folder", Kind: model.KindFolder, Token: "folder-token"})
			require.NoError(t, err)
			require.NoError(t, s.AdoptDirectory(ctx, entry, nil))
			failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "connection_error", Outcome: "not_dispatched", At: time.Now()}
			require.NoError(t, s.RecordDirectoryOnline(ctx, entry, &failure))
			meta, err := s.Metadata(ctx, entry.ID)
			require.NoError(t, err)
			req := model.AIRecoveryRequest{
				ActionID: uuid.NewString(), FailureCause: failure.Cause,
				Expected: model.AIExpected{Target: model.AITarget{Type: "directory_entry", ProfileID: scope.ProfileID, MountID: scope.MountID,
					EntryID: entry.ID, DiagnosticCycle: meta.DirectoryOnline.CycleID}, Generation: entry.Generation,
					IdentityDigest: hashAIFailure([]any{scope, entry.ID, entry.Token, entry.Remote}), InputHash: strings.Repeat("a", 64)},
				Action: model.AIRecoveryAction{DescriptorID: "refresh_directory", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: entry.ID}},
			}
			req.ActionHash = req.Digest()
			_, started, err := s.BeginAIRecovery(ctx, req)
			require.NoError(t, err)
			require.True(t, started)
			// A cleared diagnostic alone adds no post-admission observation.
			if mode != "stale" {
				require.NoError(t, s.AdoptDirectory(ctx, entry, nil))
			}
			require.NoError(t, s.RecordDirectoryOnline(ctx, entry, nil))
			if mode == "canceled_after_verification" {
				require.NoError(t, s.CancelAIRequest(ctx, req.ActionID))
			}
			_, err = s.AIRetirementEvidence(ctx)
			require.ErrorIs(t, err, model.ErrUnknownResult)
			err = s.ResolveLocalAIRetirementReceipts(ctx, time.Now())
			if mode == "stale" {
				require.ErrorIs(t, err, model.ErrUnknownResult)
				_, err = s.AIRecoveryReceipt(ctx, req.ActionID)
				require.ErrorIs(t, err, model.ErrUnknownResult)
				return
			}
			require.NoError(t, err)
			proof, err := s.AIRecoveryReceipt(ctx, req.ActionID)
			require.NoError(t, err)
			require.Equal(t, req.Expected, proof.Expected)
			require.Equal(t, req.ActionID, proof.ActionID)
			require.NoError(t, s.ResolveLocalAIRetirementReceipts(ctx, time.Now()))
			archive, err := s.AIRetirementEvidence(ctx)
			require.NoError(t, err)
			require.Equal(t, []model.AIRetiredRecovery{{Request: req, Proof: proof,
				TargetCompletion: &model.AIRetiredRecoveryCompletion{Kind: "directory", EvidenceHash: proof.AfterEvidenceHash}}}, archive.Recoveries)
		})
	}
}

func TestAIRetirementResolvesOnlyTheExactVerifiedOriginalJob(t *testing.T) {
	for _, mode := range []string{"verified", "before_admission", "corrupt_bytes", "new_generation", "unconfirmed"} {
		t.Run(mode, func(t *testing.T) {
			s, _, scope, _ := protectionFixture(t)
			en := bind(t, s, entry(t, s, "original.md"), "original-token")
			en, job := stage(t, s, en, "original local bytes")
			req := model.AIRecoveryRequest{
				ActionID: uuid.NewString(), FailureCause: "connection_error",
				Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", ProfileID: scope.ProfileID, MountID: scope.MountID, EntryID: en.ID,
					JobID: job.ID}, Generation: en.Generation, IdentityDigest: scope.IdentityHash, InputHash: strings.Repeat("b", 64)},
				Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}},
			}
			req.ActionHash = req.Digest()
			begin := func() {
				_, started, err := s.BeginAIRecovery(ctx, req)
				require.NoError(t, err)
				require.True(t, started)
			}
			if mode != "before_admission" {
				begin()
			}
			var final model.Snapshot
			if mode != "unconfirmed" {
				_, _, err := s.Prepare(ctx, job.ID)
				require.NoError(t, err)
				final = fileSnapshot(t, s, en.Token, "original local bytes")
				candidate, err := s.Confirm(ctx, job.ID, final)
				require.NoError(t, err)
				en, err = s.CommitPublication(ctx, candidate)
				require.NoError(t, err)
			}
			if mode == "before_admission" {
				begin()
			}
			if mode == "corrupt_bytes" {
				require.NoError(t, os.WriteFile(s.blobPath(final.FileData), []byte("corrupted local bytes"), 0600))
			}
			if mode == "new_generation" {
				_, _ = stage(t, s, en, "a later distinct local edit")
			}
			err := s.ResolveLocalAIRetirementReceipts(ctx, time.Now())
			if mode != "verified" {
				require.Error(t, err)
				_, err = s.AIRecoveryReceipt(ctx, req.ActionID)
				require.ErrorIs(t, err, model.ErrUnknownResult)
				return
			}
			require.NoError(t, err)
			proof, err := s.AIRecoveryReceipt(ctx, req.ActionID)
			require.NoError(t, err)
			require.Equal(t, req.Expected, proof.Expected)
			require.Equal(t, hashAIFailure(final), proof.AfterEvidenceHash)
			require.Equal(t, hashAIFailure([]any{req.ActionHash, req.Expected.InputHash, proof.AfterEvidenceHash}), proof.VerificationHash)
		})
	}
}
