package syncer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIRecoveryOriginalJobRequiresVerifiedCurrentF3(t *testing.T) {
	for _, scenario := range []string{"complete", "corrupt_body", "new_save", "identity_unavailable", "wrong_entry", "wrong_generation", "wrong_identity", "wrong_profile", "unpublished"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, source, en := setup(t, model.KindDocx)
			settings := config.DefaultAISettings()
			settings.Mode, settings.PolicyRevision, settings.AllowedMounts = "auto", 1, []model.MountID{en.MountID}
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha recovered\n\nbeta two\n"))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.Prepare(bg, job.ID); err != nil {
				t.Fatal(err)
			}
			if err = s.PauseJob(bg, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
				t.Fatal(err)
			}
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
			if err != nil {
				t.Fatal(err)
			}
			req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			req.ActionHash = ai.RecoveryHash(req)
			if result, err := e.ExecuteAIRecovery(bg, req); err != nil || result.Outcome != "pending" {
				t.Fatal(result, err)
			}
			if scenario == "unpublished" {
				e.publisher = PublisherFunc(func(context.Context, model.PublishCandidate) error {
					return errors.New("controlled publication unavailable")
				})
			}
			if err = e.SyncEntry(bg, en.ID); scenario != "unpublished" && err != nil {
				t.Fatal(err)
			}
			journal, err := s.Journal(bg, job.ID)
			if err != nil || journal.ConfirmedSnapshot == "" {
				t.Fatal("fixture has no independent readback", err)
			}
			expected := req.Expected
			checkReceipt := true
			switch scenario {
			case "corrupt_body":
				sn, err := s.Snapshot(bg, journal.ConfirmedSnapshot)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(source.directory, "blobs", string(sn.Markdown)), []byte("controlled corrupt bytes"), 0600); err != nil {
					t.Fatal(err)
				}
			case "new_save":
				if _, _, err = s.Stage(bg, en.ID, nil, strings.NewReader("new human edit\n")); err != nil {
					t.Fatal(err)
				}
			case "identity_unavailable":
				e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged }
			case "wrong_entry":
				expected.Target.EntryID, checkReceipt = model.EntryID(uuid.NewString()), false
			case "wrong_generation":
				expected.Generation++
				checkReceipt = false
			case "wrong_identity":
				expected.IdentityDigest, checkReceipt = "another-account", false
			case "wrong_profile":
				expected.Target.ProfileID, checkReceipt = model.ProfileID(uuid.NewString()), false
			}
			progress, progressErr := e.AIRecoveryProgress(bg, expected)
			if scenario == "complete" {
				if progressErr != nil || !progress.Done {
					t.Error("verified original job did not complete", progress, progressErr)
				}
			} else if progress.Done {
				t.Error("unverified or unrelated F3 completed original progress", scenario)
			}
			if checkReceipt {
				proof, receiptErr := e.AIRecoveryReceipt(bg, req.ActionID)
				if scenario == "complete" {
					if receiptErr != nil || !ai.RecoveryReceiptMatches(req, proof) {
						t.Error("verified original job receipt missing", receiptErr)
					}
				} else if receiptErr == nil {
					t.Error("unverified original F3 became a completed receipt", scenario)
				}
			}
			if source.writes != 1 {
				t.Fatal("checking original postconditions repeated a mutation", source.writes)
			}
		})
	}
}
