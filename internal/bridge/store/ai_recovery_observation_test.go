package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func TestDirectoryRecoveryRejectsMissingOrInvalidAdmissionEvidence(t *testing.T) {
	for _, scenario := range []string{"legacy_missing_time", "wrong_hash", "wrong_version", "wrong_cycle", "missing_input_hash"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, scope := openTest(t)
			en, err := s.ObserveEntry(ctx, Observation{Remote: "controlled-admission-folder", Kind: model.KindFolder, Token: "controlled-token"})
			if err != nil {
				t.Fatal(err)
			}
			failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "connection_error", Outcome: "not_dispatched", At: time.Now().Add(-time.Hour)}
			if err = s.RecordDirectoryOnline(ctx, en, &failure); err != nil {
				t.Fatal(err)
			}
			metadata, err := s.Metadata(ctx, en.ID)
			if err != nil {
				t.Fatal(err)
			}
			req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "directory_entry", ProfileID: scope.ProfileID, MountID: scope.MountID, EntryID: en.ID, DiagnosticCycle: metadata.DirectoryOnline.CycleID}, Generation: en.Generation, IdentityDigest: hashAIFailure([]any{scope, en.ID, en.Token, en.Remote}), InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "refresh_directory", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			req.ActionHash = req.Digest()
			if _, started, err := s.BeginAIRecovery(ctx, req); err != nil || !started {
				t.Fatal("admission fixture failed", err)
			}
			if err = s.AdoptDirectory(ctx, en, nil); err != nil {
				t.Fatal(err)
			}
			if err = s.RecordDirectoryOnline(ctx, en, nil); err != nil {
				t.Fatal(err)
			}
			if err = s.update(ctx, func(tx *bolt.Tx) error {
				var r aiRecoveryRecord
				if err := get(tx, "ai_recovery_receipts", req.ActionID, &r); err != nil {
					return err
				}
				switch scenario {
				case "legacy_missing_time":
					r.StartedAt = time.Time{}
					r.BeforeDirectoryVerifiedAt = time.Time{}
				case "wrong_hash":
					r.Request.ActionHash = strings.Repeat("f", 64)
				case "wrong_version":
					r.Request.Action.DescriptorVersion = 99
					r.Request.ActionHash = r.Request.Digest()
				case "wrong_cycle":
					r.Request.Expected.Target.DiagnosticCycle = "different-episode"
					r.Request.ActionHash = r.Request.Digest()
				case "missing_input_hash":
					r.Request.Expected.InputHash = ""
					r.Request.ActionHash = r.Request.Digest()
				}
				return put(tx, "ai_recovery_receipts", req.ActionID, r)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err = s.ResolveAIDirectoryRecovery(ctx, req.ActionID); err == nil {
				t.Fatal("invalid or legacy admission was promoted to success")
			}
			if _, err = s.AIRecoveryReceipt(ctx, req.ActionID); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("rejected evidence changed stored receipt", err)
			}
		})
	}
}
