package store

import (
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func TestAIRecoveryCreationIdentityRequiresOriginalOwnedJournal(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong_input", "wrong_entry", "wrong_generation", "wrong_token", "wrong_kind", "wrong_bundle", "unconfirmed_state", "conflicting_candidate", "wrong_job", "wrong_expected_identity"} {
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
			expected := model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: en.ID, JobID: job.ID}, Generation: en.Generation, IdentityDigest: hashAIFailure([]any{scope, en.ID, "", en.Kind}), InputHash: strings.Repeat("a", 64)}
			if err = s.MarkCreateUncertain(ctx, op.ID, "controlled-owned-token", "", "unknown_result", time.Now()); err != nil {
				t.Fatal(err)
			}
			if err = s.RecordCreationObserved(ctx, op.ID, "controlled-owned-token", ""); err != nil {
				t.Fatal(err)
			}
			if _, err = s.BindCreated(ctx, op.ID, "controlled-owned-token", ""); err != nil {
				t.Fatal(err)
			}
			if err = s.FinishCreate(ctx, op.ID); err != nil {
				t.Fatal(err)
			}
			snapshot := fileSnapshot(t, s, "controlled-owned-token", "controlled original bytes")
			candidate, err := s.Confirm(ctx, job.ID, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.CommitPublication(ctx, candidate); err != nil {
				t.Fatal(err)
			}
			if scenario == "wrong_expected_identity" {
				expected.IdentityDigest = "another-account"
			}
			if err = s.update(ctx, func(tx *bolt.Tx) error {
				var record model.CreateOp
				if err := get(tx, "createops", op.ID, &record); err != nil {
					return err
				}
				switch scenario {
				case "wrong_input":
					record.Input = "another-input"
				case "wrong_entry":
					record.EntryID = "another-entry"
				case "wrong_generation":
					record.Generation++
				case "wrong_token":
					record.Token = "other-resource"
				case "wrong_kind":
					record.Kind = model.KindDocx
				case "wrong_bundle":
					record.Bundle.ID = "another-bundle"
				case "unconfirmed_state":
					record.State = "unknown"
				case "conflicting_candidate":
					record.CandidateToken = "another-candidate"
				case "wrong_job":
					record.JobID = "another-job"
				}
				return put(tx, "createops", op.ID, record)
			}); err != nil {
				t.Fatal(err)
			}
			proof, err := s.VerifiedAIJobSnapshot(ctx, expected)
			if scenario == "valid" {
				if err != nil || proof.ID != snapshot.ID {
					t.Fatal("original unbound→owned proof rejected", err)
				}
			} else if err == nil {
				t.Fatal("foreign or unverified creation rebound old recovery identity", scenario)
			}
		})
	}
}
