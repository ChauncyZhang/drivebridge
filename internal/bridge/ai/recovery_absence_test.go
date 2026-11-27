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

type absentAdmissionOnlyWorker struct{ deferredRecoveryWorker }

// Delivery absence is not an independent original-job F3 observation.
func (w *absentAdmissionOnlyWorker) AIRecoveryProgress(context.Context, model.AIExpected) (model.AIRecoveryProgress, error) {
	return model.AIRecoveryProgress{}, model.ErrUnknownResult
}

func TestAbsentRecoveryMayOnlyReadmitExactAuthorizedOriginalJob(t *testing.T) {
	for _, scenario := range []string{"retry_not_dispatched", "replan_latest", "resume_dependency", "unknown", "canceled", "off", "review", "wrong_mount", "policy_changed", "namespace", "observe_pending_operation", "bad_hash", "bad_version", "bad_input", "wrong_target"} {
		t.Run(scenario, func(t *testing.T) {
			r, task, _ := waitingFixture(t)
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{task.Target.MountID}
			task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(time.Hour)
			task.Capture.Expected.InputHash = strings.Repeat("a", 64)
			task.Target.JobID, task.Capture.Expected.Target.JobID = "original-job", "original-job"
			task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
			w := &absentAdmissionOnlyWorker{deferredRecoveryWorker{err: model.ErrAIReceiptAbsent}}
			switch scenario {
			case "replan_latest", "resume_dependency", "observe_pending_operation":
				task.Recovery.Action.DescriptorID = scenario
			case "unknown":
				w.err = model.ErrUnknownResult
			case "canceled":
				task.CancellationRequested = true
			case "off":
				s.Mode = "off"
			case "review":
				s.Mode = "review"
			case "wrong_mount":
				s.AllowedMounts = nil
			case "policy_changed":
				s.PolicyRevision++
			case "namespace":
				task.Recovery.Expected.Target.NamespaceID = "namespace-operation"
			case "bad_version":
				task.Recovery.Action.DescriptorVersion = 99
			case "bad_input":
				task.Recovery.Expected.InputHash = "unbound"
			case "wrong_target":
				task.Recovery.Expected.Target.EntryID = "another-entry"
			}
			task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
			if scenario == "bad_hash" {
				task.Recovery.ActionHash = strings.Repeat("f", 64)
			}
			p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			wantExecution := scenario == "retry_not_dispatched" || scenario == "replan_latest" || scenario == "resume_dependency"
			if (got.State == "executing_recovery") != wantExecution {
				t.Fatal("wrong original-job absence admission", scenario, got.State)
			}
			if got.Recovery == nil || *got.Recovery != *task.Recovery || got.CycleID != task.CycleID || got.OwnerKey != task.OwnerKey || got.CompletedRecovery != nil || w.recoveries != 0 || w.applies != 0 {
				t.Fatal("receipt lookup replaced intent, executed or fabricated proof")
			}
		})
	}
}
