package store

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// Real cloud/codec validation and process crashes live in sync's creation
// suite. These cases isolate the acceptance transaction and its CAS guards.
func TestAICreationObservationRequiresOriginalProducerAndUnchangedOperation(t *testing.T) {
	for _, scenario := range []string{"valid", "changed_candidate", "changed_parent", "changed_input", "changed_bundle", "changed_job", "new_generation", "canceled", "legacy_binding", "legacy_time", "foreign_store", "zero_seal", "wrong_content_hash", "invalid_namespace_hash", "attention", "business_pause"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, scope := openTest(t)
			en, job := stage(t, s, entry(t, s, "controlled-new.bin"), "controlled original bytes")
			if _, _, err := s.Prepare(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.RecordPlan(ctx, job.ID, nil, job.Local); err != nil {
				t.Fatal(err)
			}
			op, err := s.PrepareCreate(ctx, job.ID, scope.FolderToken, "controlled-new.bin")
			if err != nil {
				t.Fatal(err)
			}
			if err = s.MarkCreateUncertain(ctx, op.ID, "", "", "unknown_result", time.Now()); err != nil {
				t.Fatal(err)
			}
			op, err = s.CreateForJob(ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: en.ID, JobID: job.ID}, Generation: en.Generation, IdentityDigest: hashAIFailure([]any{scope, en.ID, "", en.Kind}), InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			r.ActionHash = r.Digest()
			if _, started, err := s.BeginAIRecovery(ctx, r); err != nil || !started {
				t.Fatal(err)
			}
			observed, err := s.PrepareAICreationObservation(ctx, r.ActionID, op)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "canceled" {
				if err = s.CancelAIRequest(ctx, r.ActionID); err != nil {
					t.Fatal(err)
				}
			}
			if err = s.update(ctx, func(tx *bolt.Tx) error {
				current := op
				switch scenario {
				case "changed_candidate":
					current.CandidateToken = "other-token"
				case "changed_parent":
					current.ParentToken = "other-parent"
				case "changed_input":
					current.Input = model.BlobID(strings.Repeat("b", 64))
				case "changed_bundle":
					current.Bundle.ID = "other-bundle"
				case "changed_job":
					current.JobID = "other-job"
				case "attention":
					current.NeedsAttention = true
				case "business_pause":
					current.PausedReason = "multiple_matches"
				case "new_generation":
					latest, err := entryTx(tx, en.ID)
					if err != nil {
						return err
					}
					latest.Generation++
					return saveEntry(tx, latest)
				case "legacy_binding", "legacy_time":
					var record aiRecoveryRecord
					if err := get(tx, "ai_recovery_receipts", r.ActionID, &record); err != nil {
						return err
					}
					if scenario == "legacy_binding" {
						record.JobBinding = ""
					} else {
						record.StartedAt = time.Time{}
					}
					return put(tx, "ai_recovery_receipts", r.ActionID, record)
				}
				return put(tx, "createops", op.ID, current)
			}); err != nil {
				t.Fatal(err)
			}
			acceptor := s
			contentHash, namespaceHash := string(op.Input), strings.Repeat("c", 64)
			switch scenario {
			case "foreign_store":
				acceptor, _, _ = openTest(t)
			case "zero_seal":
				observed = AICreationObservation{}
			case "wrong_content_hash":
				contentHash = strings.Repeat("b", 64)
			case "invalid_namespace_hash":
				namespaceHash = "not-a-hash"
			}
			err = acceptor.FinishAICreationObservation(ctx, observed, "controlled-candidate", "", contentHash, namespaceHash)
			if scenario == "valid" {
				if err != nil {
					t.Fatal("unchanged original observation rejected", err)
				}
				proof, err := s.AIRecoveryReceipt(ctx, r.ActionID)
				if err != nil || proof.Expected != r.Expected || proof.ActionID != r.ActionID || proof.Outcome != "completed" {
					t.Fatal("missing original receipt", err)
				}
			} else if err == nil {
				t.Fatal("changed or foreign observation accepted", scenario)
			}
			latest, err := s.Entry(ctx, en.ID)
			if err != nil || latest.Token != "" || latest.Status == model.StatusSynced {
				t.Fatal("observation claimed or completed original creation", err)
			}
			if scenario != "valid" {
				var receipt aiRecoveryRecord
				if err := s.view(ctx, func(tx *bolt.Tx) error { return get(tx, "ai_recovery_receipts", r.ActionID, &receipt) }); err != nil || receipt.Completed != nil {
					t.Fatal("rejected transaction minted a completed receipt", err)
				}
				latestOp, err := s.CreateForJob(ctx, job.ID)
				if scenario != "changed_job" && (err != nil || latestOp.ObservationReady) {
					t.Fatal("rejected transaction saved candidate verification", err)
				}
			}
		})
	}
}
