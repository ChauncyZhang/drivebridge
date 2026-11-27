package ai

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type readRecheckWorker struct {
	deferredRecoveryWorker
	observation model.AIReadRecoveryObservation
	checks      int
}

func (w *readRecheckWorker) RecheckAIReadRecovery(context.Context, model.AIRecoveryRequest) (model.AIReadRecoveryObservation, error) {
	w.checks++
	return w.observation, nil
}

// This double supplies only the explicitly bound read observation below; it
// does not independently prove completion of a mutable original job.
func (w *readRecheckWorker) AIRecoveryProgress(context.Context, model.AIExpected) (model.AIRecoveryProgress, error) {
	return model.AIRecoveryProgress{}, model.ErrUnknownResult
}

func TestReadRecheckCannotRebindOwnerOrInventActionCompletion(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong_action", "wrong_hash", "wrong_expected", "wrong_target", "wrong_generation", "wrong_identity", "wrong_policy", "wrong_kind", "bad_input", "unknown_action", "unknown_plan", "contradictory_plan", "unchanged", "missing_capture", "off", "canceled", "mutable", "observe_pending", "future_cooldown", "inner_future_cooldown", "done_without_action_receipt"} {
		t.Run(scenario, func(t *testing.T) {
			r, task, _ := waitingFixture(t)
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 2, []model.MountID{task.Target.MountID}
			task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(time.Minute)
			task.Capture.Expected.InputHash = strings.Repeat("a", 64)
			task.Capture.Kind = model.KindDocx
			task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
			fresh := *task.Capture
			fresh.Expected.PolicyRevision = 2
			fresh.Expected.InputHash = strings.Repeat("b", 64)
			fresh.RemoteFresh = true
			progress := model.AIRecoveryProgress{PlanKind: "recover", NextAction: "retry_not_dispatched", Capture: &fresh}
			switch scenario {
			case "wrong_target":
				fresh.Expected.Target.EntryID = "foreign"
			case "wrong_generation":
				fresh.Expected.Generation++
			case "wrong_identity":
				fresh.Expected.IdentityDigest = "foreign"
			case "wrong_policy":
				fresh.Expected.PolicyRevision = 9
			case "wrong_kind":
				fresh.Kind = model.KindFile
			case "bad_input":
				fresh.Expected.InputHash = "unbound"
			case "unknown_action":
				progress.NextAction = "execute_code"
			case "unknown_plan":
				progress.PlanKind = "execute_code"
			case "contradictory_plan":
				progress.PlanKind = "merge"
			case "unchanged":
				fresh = *task.Capture
				s.PolicyRevision = 1
			case "missing_capture":
				progress.Capture = nil
			case "off":
				s.Mode = "off"
			case "canceled":
				task.CancellationRequested = true
			case "mutable":
				task.Recovery.Action.DescriptorID = "resume_dependency"
			case "observe_pending":
				task.Recovery.Action.DescriptorID = "observe_pending_operation"
			case "done_without_action_receipt":
				progress = model.AIRecoveryProgress{Done: true}
			case "inner_future_cooldown":
				progress.RetryAt = time.Now().Add(time.Hour)
			}
			task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
			w := &readRecheckWorker{deferredRecoveryWorker: deferredRecoveryWorker{err: model.ErrUnknownResult}, observation: model.AIReadRecoveryObservation{ActionID: task.Recovery.ActionID, ActionHash: task.Recovery.ActionHash, Expected: task.Recovery.Expected, Progress: &progress}}
			switch scenario {
			case "wrong_action":
				w.observation.ActionID = uuid.NewString()
			case "wrong_hash":
				w.observation.ActionHash = strings.Repeat("f", 64)
			case "wrong_expected":
				w.observation.Expected.Generation++
			case "future_cooldown":
				w.observation.RetryAt = time.Now().Add(time.Hour)
			}
			p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "valid" {
				if got.State != "executing_recovery" || got.Recovery == nil || got.Recovery.Action.DescriptorID != "retry_not_dispatched" || len(got.Previous) != 1 {
					t.Fatal("valid current observation did not advance original work", got.State)
				}
			} else if scenario == "done_without_action_receipt" {
				if got.State != "waiting_recheck" || got.Recovery != nil || len(got.Previous) != 1 {
					t.Fatal("original F3 must await its own source proof", got.State)
				}
			} else if got.State != "verifying_recovery" || got.Recovery == nil || *got.Recovery != *task.Recovery || len(got.Previous) != 0 {
				t.Fatal("malformed/unready observation advanced original action", scenario, got.State)
			}
			if got.CompletedRecovery != nil || len(got.RecoveryHistory) != 0 || got.CycleID != task.CycleID || got.OwnerKey != task.OwnerKey || w.applies != 0 || w.recoveries != 0 {
				t.Fatal("readonly observation executed or invented action success")
			}
			if scenario == "future_cooldown" && !got.NextAt.Equal(w.observation.RetryAt) {
				t.Fatal("original read cooldown changed")
			}
			if scenario == "inner_future_cooldown" && !got.NextAt.Equal(progress.RetryAt) {
				t.Fatal("progress source deadline bypassed")
			}
		})
	}
}
