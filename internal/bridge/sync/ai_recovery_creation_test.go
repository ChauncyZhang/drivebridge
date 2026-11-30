package syncer

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
)

func TestAIRecoveryCreationUsesUniqueVerifiedOriginalCandidateWithoutReupload(t *testing.T) {
	for _, scenario := range []string{"unique", "multiple_candidates", "content_mismatch", "permission_denied", "not_visible", "new_save", "canceled", "ai_off"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, base, en, job, original := unknownCreateFixture(t)
			source := &aiNamespaceProofCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
			e.source = phasedSource{source}
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
			if err != nil {
				t.Fatal(err)
			}
			for _, src := range capture.Sources {
				if src.Ref != "metadata" {
					t.Fatal("binary creation bytes entered model context")
				}
			}
			request := func(action string, capture model.AICapture) model.AIRecoveryRequest {
				r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: action, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
				r.ActionHash = ai.RecoveryHash(r)
				return r
			}
			observe := request("observe_pending_operation", capture)
			switch scenario {
			case "multiple_candidates":
				base.items = append(base.items, larkcli.DriveItem{Token: "another-controlled-candidate", Name: original.TemporaryName, Type: "file", ParentToken: original.ParentToken})
			case "content_mismatch":
				base.file = []byte("different bytes at same name")
			case "permission_denied":
				source.listErr = &larkcli.Error{Code: "permission_denied"}
			case "not_visible":
				base.items = nil
			case "new_save":
				if _, _, err = s.Stage(bg, en.ID, nil, strings.NewReader("new human content")); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				if err = s.CancelAIRequest(bg, observe.ActionID); err != nil {
					t.Fatal(err)
				}
			case "ai_off":
				settings.Mode = "off"
			}
			result, err := e.ExecuteAIRecovery(bg, observe)
			current, entryErr := s.Entry(bg, en.ID)
			if entryErr != nil || current.Token != "" || base.writes != 1 || source.renames != 0 {
				t.Fatal("observation acquired ownership or repeated a creation", entryErr, base.writes, source.renames)
			}
			if scenario != "unique" {
				if result.Outcome == "completed" || result.Outcome == "pending" {
					t.Fatal("unverified creation was accepted", scenario, result, err)
				}
				if _, err := e.AIRecoveryReceipt(bg, observe.ActionID); err == nil {
					t.Fatal("unproven creation produced a completed receipt")
				}
				return
			}
			if err != nil || result.Outcome != "completed" {
				t.Fatal("unique full-content observation failed", result, err)
			}
			progress, err := e.AIRecoveryProgress(bg, observe.Expected)
			if err != nil || progress.Done || progress.NextAction != "resume_dependency" || progress.Capture == nil {
				t.Fatal("unique observation replaced original creation completion", progress, err)
			}
			resume := request(progress.NextAction, *progress.Capture)
			if result, err := e.ExecuteAIRecovery(bg, resume); err != nil || result.Outcome != "pending" {
				t.Fatal("verified original creation cannot resume", result, err)
			}
			if err = e.SyncEntry(bg, en.ID); err != nil {
				t.Fatal(err)
			}
			current, err = s.Entry(bg, en.ID)
			if err != nil || current.Token == "" || current.Status != model.StatusSynced || base.writes != 1 || source.renames != 1 {
				t.Fatal("original creation duplicated or did not finish", err, current.Status, base.writes, source.renames)
			}
			proof, err := e.AIRecoveryReceipt(bg, resume.ActionID)
			if err != nil || !ai.RecoveryReceiptMatches(resume, proof) {
				t.Fatal("verified original creation lacks its original recovery proof", err)
			}
			progress, err = e.AIRecoveryProgress(bg, resume.Expected)
			if err != nil || !progress.Done {
				t.Fatal("bound original resource not linked to its pre-creation recovery", progress, err)
			}
			op, err := s.CreateForJob(bg, job.ID)
			if err != nil || op.ID != original.ID || op.Input != original.Input || op.Token != current.Token || op.State != "finished" {
				t.Fatal("original creation journal replaced", err)
			}
		})
	}
}
