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

func TestAIReadRecheckRequiresOriginalProducerSealAndCancellationFence(t *testing.T) {
	for _, scenario := range []string{"valid", "read_cooldown", "job_cooldown", "legacy_binding", "legacy_time", "canceled", "wrong_request", "wrong_resource", "new_generation", "completed"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, scope := openTest(t)
			en := bind(t, s, entry(t, s, "controlled-recheck.bin"), "controlled-token")
			en, job := stage(t, s, en, "original input")
			if _, _, err := s.Prepare(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.PauseJob(ctx, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
				t.Fatal(err)
			}
			r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: en.ID, JobID: job.ID}, Generation: en.Generation, IdentityDigest: hashAIFailure([]any{scope, en.ID, en.Token, en.Kind}), InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			r.ActionHash = r.Digest()
			if _, started, err := s.BeginAIRecovery(ctx, r); err != nil || !started {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Hour).UTC()
			switch scenario {
			case "read_cooldown":
				if err := s.FinishAIRecovery(ctx, r.ActionID, model.AIActionResult{ActionID: r.ActionID, Outcome: "unknown", RetryAt: deadline}, nil); err != nil {
					t.Fatal(err)
				}
			case "job_cooldown":
				if err := s.RecordJobOnlineFailure(ctx, job.ID, model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "rate_limited", Outcome: "not_dispatched", At: time.Now().UTC(), RetryAfterSeconds: 3600}); err != nil {
					t.Fatal(err)
				}
				j, err := s.Journal(ctx, job.ID)
				if err != nil || j.Online == nil {
					t.Fatal(err)
				}
				deadline = j.Online.NotBefore
			case "legacy_binding", "legacy_time", "wrong_resource":
				if err := s.update(ctx, func(tx *bolt.Tx) error {
					if scenario == "wrong_resource" {
						current, err := entryTx(tx, en.ID)
						if err != nil {
							return err
						}
						current.Token = "other-resource"
						return saveEntry(tx, current)
					}
					var record aiRecoveryRecord
					if err := get(tx, "ai_recovery_receipts", r.ActionID, &record); err != nil {
						return err
					}
					if scenario == "legacy_binding" {
						record.ReadBinding = ""
					} else {
						record.StartedAt = time.Time{}
					}
					return put(tx, "ai_recovery_receipts", r.ActionID, record)
				}); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				if err := s.CancelAIRequest(ctx, r.ActionID); err != nil {
					t.Fatal(err)
				}
			case "wrong_request":
				r.Expected.PolicyRevision++
				r.ActionHash = r.Digest()
			case "new_generation":
				stage(t, s, en, "new human bytes")
			case "completed":
				if err := s.FinishAIRecovery(ctx, r.ActionID, model.AIActionResult{ActionID: r.ActionID, Outcome: "completed"}, &model.AICompletedRecovery{ActionID: r.ActionID}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.AIReadRecoveryRecheck(ctx, r)
			switch scenario {
			case "valid":
				if err != nil || !got.IsZero() {
					t.Fatal("original current pending recheck lost", got, err)
				}
			case "read_cooldown", "job_cooldown":
				if err != nil || !got.Equal(deadline) {
					t.Fatal("original source deadline changed", got, deadline, err)
				}
			case "new_generation":
				if !errors.Is(err, model.ErrGenerationChanged) {
					t.Fatal("new human generation did not become stale", err)
				}
			default:
				if err == nil {
					t.Fatal("unsealed/changed/canceled request admitted readonly recheck", scenario)
				}
			}
		})
	}
}
