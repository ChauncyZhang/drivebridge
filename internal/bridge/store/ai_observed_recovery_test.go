package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// Codec/blob verification is exercised by the real engine crash suite. These
// cases isolate the subsequent metadata CAS and original admission boundary.
func TestObservedRecoveryCommitRejectsChangedOriginalJournalAndProducer(t *testing.T) {
	for _, scenario := range []string{"valid", "changed_result", "changed_operation", "changed_entry", "legacy_binding", "legacy_time", "missing_result", "mutated_evidence", "foreign_store", "wrong_action"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, scope := openTest(t)
			en, err := s.ObserveEntry(ctx, Observation{Remote: "controlled-observe.md", Kind: model.KindDocx, Token: "controlled-token"})
			if err != nil {
				t.Fatal(err)
			}
			en, job := stage(t, s, en, "original bytes")
			if _, _, err = s.Prepare(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			ops := []model.Operation{{ID: "original-op", Payload: json.RawMessage(`{"before_snapshot":"before"}`)}}
			if err = s.RecordPlan(ctx, job.ID, ops, job.Local); err != nil {
				t.Fatal(err)
			}
			if err = s.RecordOperation(ctx, job.ID, 0, json.RawMessage(`{"after_snapshot":"after"}`)); err != nil {
				t.Fatal(err)
			}
			if err = s.PauseJob(ctx, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
				t.Fatal(err)
			}
			r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: en.ID, JobID: job.ID}, Generation: en.Generation, IdentityDigest: scope.IdentityHash, InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			r.ActionHash = r.Digest()
			if _, started, err := s.BeginAIRecovery(ctx, r); err != nil || !started {
				t.Fatal(err)
			}
			if pending, err := s.AIJobRecoveryPending(ctx, r.ActionID, time.Now()); err != nil || pending {
				t.Fatal("observation obtained generic job admission", err)
			}
			if err := s.AdmitAIRecoveryJob(ctx, r, true, time.Now()); err == nil {
				t.Fatal("observation descriptor directly resumed mutable job")
			}
			observed, err := s.PrepareAIObservedRecovery(ctx, r.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "mutated_evidence" {
				observed.Journal.Desired = "changed"
			}
			if err = s.update(ctx, func(tx *bolt.Tx) error {
				switch scenario {
				case "changed_result", "changed_operation", "missing_result":
					j, err := jobTx(tx, job.ID)
					if err != nil {
						return err
					}
					if scenario == "changed_result" {
						j.Results[0] = json.RawMessage(`{"after_snapshot":"other"}`)
					}
					if scenario == "changed_operation" {
						j.Operations[0].ID = "foreign-op"
					}
					if scenario == "missing_result" {
						delete(j.Results, 0)
					}
					return saveJob(tx, j)
				case "changed_entry":
					current, err := entryTx(tx, en.ID)
					if err != nil {
						return err
					}
					current.Remote = "changed-path"
					return saveEntry(tx, current)
				case "legacy_binding", "legacy_time", "wrong_action":
					var record aiRecoveryRecord
					if err := get(tx, "ai_recovery_receipts", r.ActionID, &record); err != nil {
						return err
					}
					if scenario == "legacy_binding" {
						record.JobBinding = ""
					}
					if scenario == "legacy_time" {
						record.StartedAt = time.Time{}
					}
					if scenario == "wrong_action" {
						record.Request.Action.DescriptorID = "resume_dependency"
						record.Request.ActionHash = record.Request.Digest()
					}
					return put(tx, "ai_recovery_receipts", r.ActionID, record)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			acceptor := s
			if scenario == "foreign_store" {
				acceptor, _, _ = openTest(t)
			}
			proof, err := acceptor.FinishAIObservedRecovery(ctx, observed)
			if scenario == "valid" {
				if err != nil || proof.ActionID != r.ActionID || proof.Expected != r.Expected || proof.Outcome != "completed" {
					t.Fatal("unchanged metadata acceptance failed", err)
				}
			} else if err == nil {
				t.Fatal("changed/unowned observation committed", scenario)
			}
			j, err := s.Journal(ctx, job.ID)
			if err != nil || j.Job.State != model.StatusBlocked || j.ConfirmedSnapshot != "" {
				t.Fatal("read observation completed/resumed original job", err)
			}
		})
	}
}
