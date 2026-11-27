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

type absentReadWorker struct {
	deferredRecoveryWorker
	progress    model.AIRecoveryProgress
	progressErr error
	checks      int
}

func (w *absentReadWorker) AIRecoveryProgress(context.Context, model.AIExpected) (model.AIRecoveryProgress, error) {
	w.checks++
	return w.progress, w.progressErr
}

func TestAbsentReadProgressCannotBypassUnknownReceiptOrCurrentBinding(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong_target", "wrong_generation", "wrong_identity", "wrong_policy", "wrong_kind", "bad_input", "unknown_action", "unknown_plan", "missing_capture", "progress_error", "unknown_receipt", "off", "review", "revoked_mount", "canceled", "bad_original_hash", "mutable_unknown_same_policy", "observe_pending", "future_cooldown", "new_save"} {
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
			w := &absentReadWorker{deferredRecoveryWorker: deferredRecoveryWorker{err: model.ErrAIReceiptAbsent}, progress: model.AIRecoveryProgress{PlanKind: "recover", NextAction: "retry_not_dispatched", Capture: &fresh}}
			switch scenario {
			case "wrong_target":
				fresh.Expected.Target.EntryID = "foreign"
			case "wrong_generation":
				fresh.Expected.Generation++
			case "wrong_identity":
				fresh.Expected.IdentityDigest = "foreign"
			case "wrong_policy":
				fresh.Expected.PolicyRevision++
			case "wrong_kind":
				fresh.Kind = model.KindFile
			case "bad_input":
				fresh.Expected.InputHash = "unbound"
			case "unknown_action":
				w.progress.NextAction = "execute_code"
			case "unknown_plan":
				w.progress.PlanKind = "execute_code"
			case "missing_capture":
				w.progress.Capture = nil
			case "progress_error":
				w.progressErr = errors.New("controlled worker unavailable")
			case "unknown_receipt":
				w.err = model.ErrUnknownResult
			case "off":
				s.Mode = "off"
			case "review":
				s.Mode = "review"
			case "revoked_mount":
				s.AllowedMounts = nil
			case "canceled":
				task.CancellationRequested = true
			case "mutable_unknown_same_policy":
				task.Recovery.Action.DescriptorID = "resume_dependency"
				// A current-policy unknown mutable request must remain an
				// observation. Newer-policy original-job revalidation has its
				// own independently bound progress and no-replay tests.
				task.Capture.Expected.PolicyRevision = s.PolicyRevision
				task.Recovery.Expected = task.Capture.Expected
				w.err = model.ErrUnknownResult
			case "observe_pending":
				task.Recovery.Action.DescriptorID = "observe_pending_operation"
			case "future_cooldown":
				w.progress.RetryAt = time.Now().Add(time.Hour)
			case "new_save":
				w.progress = model.AIRecoveryProgress{Stale: true}
			}
			task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
			if scenario == "bad_original_hash" {
				task.Recovery.ActionHash = strings.Repeat("f", 64)
			}
			p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "valid" {
				if got.State != "executing_recovery" || got.Recovery == nil || len(got.Previous) != 1 || len(got.Previous[0].EvidenceRefs) != 1 {
					t.Fatal("explicit absence did not advance original work", got.State)
				}
			} else {
				want := "verifying_recovery"
				if scenario == "new_save" {
					want = "stale"
				}
				if scenario == "canceled" {
					want = "canceled"
				}
				if got.State != want || got.Recovery == nil || *got.Recovery != *task.Recovery || len(got.Previous) != 0 {
					t.Fatal("invalid absence progress advanced or replaced original request", scenario, got.State)
				}
			}
			if got.OwnerKey != task.OwnerKey || got.CycleID != task.CycleID || got.CompletedRecovery != nil || w.applies != 0 || w.recoveries != 0 {
				t.Fatal("absence observation reset owner/budget or executed a mutation")
			}
			if scenario == "future_cooldown" && !got.NextAt.Equal(w.progress.RetryAt) {
				t.Fatal("original source deadline lost")
			}
		})
	}
}
