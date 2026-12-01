package ai

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type acceptedApplyGuardWorker struct {
	diagnosticWorker
	receipt       model.AIApplyReceipt
	progress      model.AIRecoveryProgress
	receiptErr    error
	completionErr error
	progressErr   error
	reads         int
}

func (w *acceptedApplyGuardWorker) ReceiptAI(context.Context, model.MountID, string) (model.AIApplyReceipt, error) {
	w.reads++
	return w.receipt, w.receiptErr
}
func (w *acceptedApplyGuardWorker) CompletedAI(context.Context, model.MountID, string) (model.AICompletedRepair, error) {
	return model.AICompletedRepair{}, w.completionErr
}
func (w *acceptedApplyGuardWorker) AIRecoveryProgress(context.Context, model.AIExpected) (model.AIRecoveryProgress, error) {
	return w.progress, w.progressErr
}

func TestAcceptedApplyHandoffBindsReceiptProgressAndCurrentAuthorization(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong_request", "wrong_validation", "wrong_candidate", "wrong_entry", "bad_job", "wrong_generation", "wrong_origin", "missing_time", "changed_receipt", "bad_original_input", "wrong_target", "new_save", "wrong_identity", "wrong_policy", "wrong_kind", "bad_fresh_input", "unknown_action", "semantic_plan", "cooldown", "receipt_error", "progress_error", "unknown_receipt", "off", "review", "revoked_mount", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			repo, task, _ := waitingFixture(t)
			task.State = "verifying"
			task.Capture.Kind = model.KindDocx
			task.Capture.Expected.InputHash = strings.Repeat("a", 64)
			task.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: uuid.NewString(), CandidateHash: strings.Repeat("b", 64), Expected: task.Capture.Expected}
			receipt := model.AIApplyReceipt{RequestID: task.Apply.RequestID, ValidationID: task.Apply.ValidationID, CandidateHash: task.Apply.CandidateHash, EntryID: task.Target.EntryID, JobID: model.JobID(uuid.NewString()), Generation: 2, Origin: "ai", AcceptedAt: time.Now()}
			fresh := *task.Capture
			fresh.Expected.Target.JobID, fresh.Expected.Target.ConflictID, fresh.Expected.Target.DiagnosticCycle = receipt.JobID, "", string(task.Target.JobID)
			fresh.Expected.Generation, fresh.Expected.PolicyRevision, fresh.Expected.InputHash = 2, 2, strings.Repeat("c", 64)
			w := &acceptedApplyGuardWorker{receipt: receipt, completionErr: model.ErrAIJobBlocked, progress: model.AIRecoveryProgress{PlanKind: "recover", NextAction: "retry_not_dispatched", Capture: &fresh}}
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 2, []model.MountID{task.Target.MountID}
			switch scenario {
			case "wrong_request":
				w.receipt.RequestID = uuid.NewString()
			case "wrong_validation":
				w.receipt.ValidationID = uuid.NewString()
			case "wrong_candidate":
				w.receipt.CandidateHash = strings.Repeat("d", 64)
			case "wrong_entry":
				w.receipt.EntryID = "other-entry"
			case "bad_job":
				w.receipt.JobID = "invalid"
			case "wrong_generation":
				w.receipt.Generation++
			case "wrong_origin":
				w.receipt.Origin = "human"
			case "missing_time":
				w.receipt.AcceptedAt = time.Time{}
			case "changed_receipt":
				task.Receipt = &receipt
				w.receipt.AcceptedAt = receipt.AcceptedAt.Add(time.Second)
			case "bad_original_input":
				task.Apply.Expected.InputHash = "invalid"
			case "wrong_target":
				fresh.Expected.Target.EntryID = "other-entry"
			case "new_save":
				fresh.Expected.Generation++
			case "wrong_identity":
				fresh.Expected.IdentityDigest = "other-account"
			case "wrong_policy":
				fresh.Expected.PolicyRevision++
			case "wrong_kind":
				fresh.Kind = model.KindFolder
			case "bad_fresh_input":
				fresh.Expected.InputHash = "invalid"
			case "unknown_action":
				w.progress.NextAction = "run_code"
			case "semantic_plan":
				w.progress.PlanKind, w.progress.NextAction = "merge", ""
			case "cooldown":
				w.progress.RetryAt = time.Now().Add(time.Hour)
			case "receipt_error":
				w.receiptErr = errors.New("controlled unavailable")
			case "progress_error":
				w.progressErr = errors.New("controlled unavailable")
			case "unknown_receipt":
				w.completionErr = model.ErrUnknownResult
			case "off":
				s.Mode = "off"
			case "review":
				s.Mode = "review"
			case "revoked_mount":
				s.AllowedMounts = nil
			case "canceled":
				task.CancellationRequested = true
			}
			p := Pipeline{Repository: repo, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "valid" {
				if got.State != "executing_recovery" || got.Recovery == nil || got.Recovery.Expected != fresh.Expected || got.Recovery.Action.DescriptorID != "retry_not_dispatched" {
					t.Fatal("bound accepted job not handed off", got.State)
				}
			} else if got.State == "executing_recovery" || got.Recovery != nil {
				t.Fatal("foreign or unauthorized accepted-job handoff", scenario, got.State)
			}
			if scenario == "off" || scenario == "review" || scenario == "revoked_mount" {
				if got.State != "waiting_condition" || got.Wait == nil || got.Wait.ResumeState != "verifying" || w.reads != 0 {
					t.Fatal("disabled accepted repair lost automatic observation", got.State)
				}
			}
			if scenario == "canceled" && (got.State != "canceled" || w.reads != 0) {
				t.Fatal("canceled accepted repair continued")
			}
			if scenario == "cooldown" && !got.NextAt.Equal(w.progress.RetryAt) {
				t.Fatal("accepted job cooldown shortened")
			}
			if got.Apply != task.Apply || got.Target != task.Target || got.OwnerKey != task.OwnerKey || got.CycleID != task.CycleID || got.Completed != nil || w.applies != 0 || w.recoveries != 0 {
				t.Fatal("handoff changed original intent/owner or performed a mutation")
			}
		})
	}
}
