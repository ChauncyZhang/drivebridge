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

func TestAIJobRecoveryContinuationRequiresOriginalAdmission(t *testing.T) {
	for _, scenario := range []string{"valid", "legacy_binding", "legacy_time", "wrong_binding", "wrong_hash", "wrong_version", "wrong_descriptor", "wrong_argument", "namespace", "bad_input", "wrong_request_id", "wrong_result_id", "canceled", "retry_after", "source_cooldown", "unknown_operation", "new_save", "resource_changed", "bundle_changed", "already_admitted", "invalid_result"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, scope := openTest(t)
			en := bind(t, s, entry(t, s, "controlled-recovery.bin"), "controlled-token")
			en, job := stage(t, s, en, "original input")
			if _, _, err := s.Prepare(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.PauseJob(ctx, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
				t.Fatal(err)
			}
			req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: en.ID, JobID: job.ID}, Generation: en.Generation, IdentityDigest: hashAIFailure([]any{scope, en.ID, en.Token, en.Kind}), InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			req.ActionHash = req.Digest()
			if _, started, err := s.BeginAIRecovery(ctx, req); err != nil || !started {
				t.Fatal("admission fixture", err)
			}
			if scenario == "new_save" {
				stage(t, s, en, "new human input")
			}
			if scenario == "already_admitted" {
				if err := s.ResumeJob(ctx, job.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.update(ctx, func(tx *bolt.Tx) error {
				var record aiRecoveryRecord
				if err := get(tx, "ai_recovery_receipts", req.ActionID, &record); err != nil {
					return err
				}
				switch scenario {
				case "legacy_binding":
					record.JobBinding = ""
				case "legacy_time":
					record.StartedAt = time.Time{}
				case "wrong_binding":
					record.JobBinding = strings.Repeat("f", 64)
				case "wrong_version":
					record.Request.Action.DescriptorVersion = 99
				case "wrong_descriptor":
					record.Request.Action.DescriptorID = "observe_pending_operation"
				case "wrong_argument":
					record.Request.Action.Arguments.EntryID = "foreign-entry"
				case "namespace":
					record.Request.Expected.Target.NamespaceID = "foreign-operation"
				case "bad_input":
					record.Request.Expected.InputHash = strings.Repeat("z", 64)
				case "wrong_request_id":
					record.Request.ActionID = uuid.NewString()
				case "wrong_result_id":
					record.Result.ActionID = uuid.NewString()
				case "canceled":
					if err := tx.Bucket([]byte("meta")).Put([]byte("ai_canceled:"+req.ActionID), []byte("1")); err != nil {
						return err
					}
				case "invalid_result":
					record.Result.Outcome = "rejected"
				case "retry_after":
					record.Result.RetryAt = time.Now().Add(time.Hour)
				case "source_cooldown", "unknown_operation", "bundle_changed":
					j, err := jobTx(tx, job.ID)
					if err != nil {
						return err
					}
					if scenario == "source_cooldown" {
						j.Online = &model.OnlineRecord{NotBefore: time.Now().Add(time.Hour)}
					}
					if scenario == "unknown_operation" {
						j.Operations = []model.Operation{{}}
						j.Results = map[int]json.RawMessage{}
					}
					if scenario == "bundle_changed" {
						j.Job.Bundle.ID = "another-bundle"
					}
					if err = saveJob(tx, j); err != nil {
						return err
					}
				case "resource_changed":
					current, err := entryTx(tx, en.ID)
					if err != nil {
						return err
					}
					current.Token = "other-token"
					if err = saveEntry(tx, current); err != nil {
						return err
					}
				}
				record.Request.ActionHash = record.Request.Digest()
				if scenario == "wrong_hash" {
					record.Request.ActionHash = strings.Repeat("f", 64)
				}
				return put(tx, "ai_recovery_receipts", req.ActionID, record)
			}); err != nil {
				t.Fatal(err)
			}
			pending, err := s.AIJobRecoveryPending(ctx, req.ActionID, time.Now())
			if scenario == "valid" {
				if err != nil || !pending {
					t.Fatal("original pending admission lost", err)
				}
			} else if pending {
				t.Fatal("invalid/unknown admission became runnable", scenario)
			}
			admitErr := s.AdmitAIRecoveryJob(ctx, req, false, time.Now())
			if scenario == "valid" || scenario == "already_admitted" {
				if admitErr != nil {
					t.Fatal("original admission failed", admitErr)
				}
			} else if admitErr == nil {
				t.Fatal("invalid original admission committed", scenario)
			}
			if _, err := s.AIRecoveryReceipt(ctx, req.ActionID); err == nil {
				t.Fatal("admission eligibility invented completion")
			}
		})
	}
}
