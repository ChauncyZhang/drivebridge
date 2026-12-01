package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func TestAIReadObservationCommitsOnlyOriginalVerifiedResult(t *testing.T) {
	for _, scenario := range []string{"admission_observed", "existing_intent_observed", "binary_observed", "wrong_size", "wrong_resource", "new_generation", "corrupt_snapshot", "mutation_descriptor", "empty_input", "wrong_account", "canceled", "legacy_binding", "wrong_stored_action"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, scope := openTest(t)
			en := bind(t, s, entry(t, s, "controlled-read.bin"), "controlled-resource")
			en, job := stage(t, s, en, "original local input")
			if _, _, err := s.Prepare(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.PauseJob(ctx, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
				t.Fatal(err)
			}
			request := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: en.ID, JobID: job.ID}, Generation: en.Generation, IdentityDigest: hashAIFailure([]any{scope, en.ID, en.Token, en.Kind}), InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			snapshot := fileSnapshot(t, s, en.Token, "actual verified remote bytes")
			switch scenario {
			case "corrupt_snapshot":
				if err := os.WriteFile(s.blobPath(snapshot.FileData), []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
			case "mutation_descriptor":
				request.Action.DescriptorID = "retry_not_dispatched"
			case "empty_input":
				request.Expected.InputHash = ""
			case "wrong_account":
				request.Expected.IdentityDigest = "another-account"
			case "canceled":
				if err := s.CancelAIRequest(ctx, request.ActionID); err != nil {
					t.Fatal(err)
				}
			}
			request.ActionHash = request.Digest()
			positive := scenario == "admission_observed" || scenario == "existing_intent_observed" || scenario == "binary_observed"
			admission := scenario == "admission_observed" || scenario == "corrupt_snapshot" || scenario == "mutation_descriptor" || scenario == "empty_input" || scenario == "wrong_account" || scenario == "canceled"
			var operationErr error
			if admission {
				observed, err := s.PrepareAIReadObservation(ctx, snapshot.ID)
				operationErr = err
				if err == nil {
					_, _, operationErr = s.BeginAIRecovery(ctx, request, observed)
				}
			} else {
				if _, started, err := s.BeginAIRecovery(ctx, request); err != nil || !started {
					t.Fatal("original admission missing", err)
				}
				if scenario == "existing_intent_observed" {
					observed, err := s.PrepareAIReadObservation(ctx, snapshot.ID)
					if err != nil {
						t.Fatal(err)
					}
					_, started, err := s.BeginAIRecovery(ctx, request, observed)
					operationErr = err
					if started {
						t.Fatal("existing readonly intent was replaced")
					}
				} else {
					if scenario == "new_generation" {
						stage(t, s, en, "new human input")
					}
					if scenario == "legacy_binding" || scenario == "wrong_stored_action" {
						if err := s.update(ctx, func(tx *bolt.Tx) error {
							var r aiRecoveryRecord
							if err := get(tx, "ai_recovery_receipts", request.ActionID, &r); err != nil {
								return err
							}
							if scenario == "legacy_binding" {
								r.ReadBinding = ""
							} else {
								r.Request.ActionID = uuid.NewString()
							}
							return put(tx, "ai_recovery_receipts", request.ActionID, r)
						}); err != nil {
							t.Fatal(err)
						}
					}
					body := []byte("actual verified remote bytes")
					hash := sha256.Sum256(body)
					identity := model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(hash[:]), StartedAt: time.Now().UTC(), CompletedAt: time.Now().UTC()}
					token, size := en.Token, int64(len(body))
					if scenario == "wrong_size" {
						size++
					}
					if scenario == "wrong_resource" {
						token = "another-resource"
					}
					_, operationErr = s.SaveAIRecoveryFileSnapshot(ctx, request.ActionID, token, identity, bytes.NewReader(body), size)
				}
			}
			proof, receiptErr := s.AIRecoveryReceipt(ctx, request.ActionID)
			if positive {
				if operationErr != nil || receiptErr != nil || proof.ActionID != request.ActionID || proof.Expected != request.Expected || proof.Outcome != "completed" || proof.VerificationHash == "" {
					t.Fatal("original actual observation missing its atomic receipt", operationErr, receiptErr)
				}
				var record aiRecoveryRecord
				if err := s.view(ctx, func(tx *bolt.Tx) error { return get(tx, "ai_recovery_receipts", request.ActionID, &record) }); err != nil || record.ObservationSnapshot == "" {
					t.Fatal("receipt lacks durable snapshot association", err)
				}
				if pending, err := s.AIReadRecoveryPending(ctx, request.ActionID, time.Now()); err != nil || pending {
					t.Fatal("completed read can be repeated", err)
				}
			} else {
				if operationErr == nil || receiptErr == nil {
					t.Fatal("invalid observation created a completed receipt", scenario, operationErr, receiptErr)
				}
				if admission {
					if _, err := s.AIRecoveryIntent(ctx, request.ActionID); !errors.Is(err, ErrNotFound) {
						t.Fatal("rejected observed admission committed a partial intent", err)
					}
				}
			}
		})
	}
}
