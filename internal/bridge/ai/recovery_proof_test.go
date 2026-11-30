package ai

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type recoveryProofWorker struct {
	diagnosticWorker
	proof model.AICompletedRecovery
}

func (w *recoveryProofWorker) CompletedRecoveryAI(context.Context, model.MountID, string) (model.AICompletedRecovery, error) {
	return w.proof, nil
}

func TestRecoveryProofMustMatchOriginalRequestBeforeCompletion(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong_action", "wrong_expected", "wrong_descriptor", "wrong_version", "wrong_before", "missing_after", "wrong_verification_hash", "missing_time", "not_completed"} {
		t.Run(scenario, func(t *testing.T) {
			r, task, _ := waitingFixture(t)
			s := config.DefaultAISettings()
			s.Mode = "off"
			task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(time.Hour)
			task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
			task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
			proof := model.AICompletedRecovery{ActionID: task.Recovery.ActionID, DescriptorID: task.Recovery.Action.DescriptorID, DescriptorVersion: 1, Expected: task.Recovery.Expected, BeforeEvidenceHash: task.Recovery.Expected.InputHash, AfterEvidenceHash: "actual-observation-hash", Outcome: "completed", CompletedAt: time.Now().UTC()}
			proof.VerificationHash = hashJSON([]any{task.Recovery.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
			switch scenario {
			case "wrong_action":
				proof.ActionID = uuid.NewString()
			case "wrong_expected":
				proof.Expected.Generation++
			case "wrong_descriptor":
				proof.DescriptorID = "retry_not_dispatched"
			case "wrong_version":
				proof.DescriptorVersion = 99
			case "wrong_before":
				proof.BeforeEvidenceHash = "other-input"
			case "missing_after":
				proof.AfterEvidenceHash = ""
			case "wrong_verification_hash":
				proof.VerificationHash = "unverified"
			case "missing_time":
				proof.CompletedAt = time.Time{}
			case "not_completed":
				proof.Outcome = "pending"
			}
			w := &recoveryProofWorker{proof: proof}
			p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "valid" {
				if got.State != "waiting_condition" || got.CompletedRecovery == nil || got.Wait == nil || got.Wait.ResumeState != "verifying_recovery" {
					t.Fatal("valid original receipt not observed with AIoff", got.State)
				}
			} else if got.CompletedRecovery != nil || got.State == "completed" || got.State == "learning" {
				t.Fatal("unrelated or incomplete receipt falsely completed original task", got.State)
			}
			if w.applies != 0 || w.recoveries != 0 || got.Recovery == nil || got.Recovery.ActionID != task.Recovery.ActionID {
				t.Fatal("receipt validation replayed or replaced original request")
			}
		})
	}
}

func TestRecoveryActionReceiptNeedsOriginalProgressCapability(t *testing.T) {
	r, task, _ := waitingFixture(t)
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{task.Target.MountID}
	task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(time.Hour)
	task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
	task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
	proof := model.AICompletedRecovery{ActionID: task.Recovery.ActionID, DescriptorID: "refresh_metadata", DescriptorVersion: 1, Expected: task.Recovery.Expected, BeforeEvidenceHash: task.Recovery.Expected.InputHash, AfterEvidenceHash: "verified-refresh", Outcome: "completed", CompletedAt: time.Now()}
	proof.VerificationHash = hashJSON([]any{task.Recovery.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
	w := &recoveryProofWorker{proof: proof} // Original progress interface intentionally absent.
	p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	got, err := p.Process(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	if got.State == "learning" || got.State == "completed" {
		t.Fatal("a refresh receipt replaced original job F3", got.State)
	}
	if got.Recovery == nil || got.Recovery.ActionID != task.Recovery.ActionID || got.CycleID != task.CycleID || w.applies != 0 || w.recoveries != 0 {
		t.Fatal("waiting for original progress lost or replayed original request")
	}
}
