package ai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type absentApplyWorker struct {
	diagnosticWorker
	fresh      model.AICapture
	receiptErr error
	captureErr error
	captures   int
}

func (w *absentApplyWorker) CaptureAI(context.Context, model.AITarget) (model.AICapture, error) {
	w.captures++
	return w.fresh, w.captureErr
}
func (w *absentApplyWorker) CompletedAI(context.Context, model.MountID, string) (model.AICompletedRepair, error) {
	return model.AICompletedRepair{}, w.receiptErr
}

func TestAbsentApplyRequiresExplicitAbsenceCurrentBindingAndCompleteAudit(t *testing.T) {
	for _, scenario := range []string{"valid", "unknown_receipt", "blocked_receipt", "off", "review", "revoked_mount", "canceled", "wrong_target", "wrong_generation", "wrong_identity", "wrong_policy", "wrong_kind", "invalid_input", "bad_candidate", "bad_original_input", "bad_request_id", "bad_validation_id", "no_capture", "no_response", "already_accepted", "mutable_recovery", "future_cooldown", "not_fresh", "unknown_dispatch", "worker_error"} {
		t.Run(scenario, func(t *testing.T) {
			repo, task, _ := waitingFixture(t)
			task.State = "verifying"
			task.Capture.Expected.InputHash = strings.Repeat("a", 64)
			task.Capture.Kind, task.Capture.RemoteFresh = model.KindDocx, true
			task.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: uuid.NewString(), CandidateHash: strings.Repeat("b", 64), Expected: task.Capture.Expected}
			task.Response = &model.AIResponse{Kind: "merge"}
			original := *task.Apply
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 2, []model.MountID{task.Target.MountID}
			fresh := *task.Capture
			fresh.Expected.PolicyRevision, fresh.Expected.InputHash = 2, strings.Repeat("c", 64)
			w := &absentApplyWorker{fresh: fresh, receiptErr: model.ErrAIReceiptAbsent}
			switch scenario {
			case "unknown_receipt":
				w.receiptErr = model.ErrUnknownResult
			case "blocked_receipt":
				w.receiptErr = model.ErrAIJobBlocked
			case "off":
				s.Mode = "off"
			case "review":
				s.Mode = "review"
			case "revoked_mount":
				s.AllowedMounts = nil
			case "canceled":
				task.CancellationRequested = true
			case "wrong_target":
				w.fresh.Expected.Target.EntryID = "other-entry"
			case "wrong_generation":
				w.fresh.Expected.Generation++
			case "wrong_identity":
				w.fresh.Expected.IdentityDigest = "other-identity"
			case "wrong_policy":
				w.fresh.Expected.PolicyRevision++
			case "wrong_kind":
				w.fresh.Kind = model.KindFolder
			case "invalid_input":
				w.fresh.Expected.InputHash = "invalid"
			case "bad_candidate":
				task.Apply.CandidateHash = "invalid"
			case "bad_original_input":
				task.Apply.Expected.InputHash = "invalid"
			case "bad_request_id":
				task.Apply.RequestID = "invalid"
			case "bad_validation_id":
				task.Apply.ValidationID = "invalid"
			case "no_capture":
				task.Capture = nil
			case "no_response":
				task.Response = nil
			case "already_accepted":
				task.Receipt = &model.AIApplyReceipt{RequestID: original.RequestID}
			case "mutable_recovery":
				task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString()}
			case "future_cooldown":
				w.fresh.Failure = model.OnlineFailure{At: time.Now().UTC(), RetryAfterSeconds: 600}
			case "not_fresh":
				w.fresh.RemoteFresh = false
			case "unknown_dispatch":
				w.fresh.Failure.Outcome = "dispatched_unconfirmed"
			case "worker_error":
				w.captureErr = errors.New("controlled unavailable")
			}
			p := Pipeline{Repository: repo, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "valid" {
				if got.State != "validating" || got.Apply != nil || got.Capture == nil || got.Capture.Expected != w.fresh.Expected || len(got.Previous) != 1 || len(got.Previous[0].EvidenceRefs) != 1 {
					t.Fatal("explicit absence did not revalidate", got.State)
				}
				raw, err := repo.Artifact(context.Background(), got.Previous[0].EvidenceRefs[0])
				var archived model.AIApplyRequest
				if err != nil || json.Unmarshal(raw, &archived) != nil || archived != original {
					t.Fatal("archived request incomplete", err)
				}
			} else {
				want := "verifying"
				if scenario == "canceled" {
					want = "canceled"
				}
				if scenario == "blocked_receipt" {
					want = "stopped"
				}
				if got.State != want || got.Apply != task.Apply || len(got.Previous) != 0 {
					t.Fatal("unproved absence or current binding advanced", scenario, got.State)
				}
			}
			if scenario == "future_cooldown" && !got.NextAt.Equal(RetryAfterDeadline(w.fresh.Failure)) {
				t.Fatal("source cooldown shortened")
			}
			if got.OwnerKey != task.OwnerKey || got.CycleID != task.CycleID || got.EpisodeID != task.EpisodeID || got.Completed != nil || w.applies != 0 || w.recoveries != 0 {
				t.Fatal("absence changed owner/cycle or executed a mutation")
			}
			if (scenario == "unknown_receipt" || scenario == "blocked_receipt" || scenario == "off" || scenario == "review" || scenario == "revoked_mount" || scenario == "canceled" || scenario == "already_accepted") && w.captures != 0 {
				t.Fatal("passive or accepted intent captured new input")
			}
		})
	}
}
