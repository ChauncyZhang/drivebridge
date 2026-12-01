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

func TestPolicyChangeVerifiesSavedIntentBeforeDiscardingOrSendingAnything(t *testing.T) {
	for _, kind := range []string{"apply", "recovery"} {
		for _, scenario := range []string{"policy_changed", "off", "review", "revoked_mount", "canceled"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				r, task, _ := waitingFixture(t)
				s := config.DefaultAISettings()
				s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{task.Target.MountID}
				task.Capture.Expected.InputHash = strings.Repeat("a", 64)
				wantPhase := "verifying"
				if kind == "apply" {
					task.State = "executing"
					task.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), Expected: task.Capture.Expected}
				} else {
					task.State = "executing_recovery"
					task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
					task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
					wantPhase = "verifying_recovery"
				}
				task.NextAt = time.Now().Add(time.Hour).UTC()
				switch scenario {
				case "policy_changed":
					s.PolicyRevision++
				case "off":
					s.Mode = "off"
				case "review":
					s.Mode = "review"
				case "revoked_mount":
					s.AllowedMounts = nil
				case "canceled":
					task.CancellationRequested = true
				}
				w := &diagnosticWorker{}
				p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
				got, err := p.Process(context.Background(), task)
				if err != nil || got.State != wantPhase || got.Apply != task.Apply || got.Recovery != task.Recovery || got.Capture != task.Capture || got.CycleID != task.CycleID || got.OwnerKey != task.OwnerKey || !got.NextAt.Equal(task.NextAt) || w.applies != 0 || w.recoveries != 0 {
					t.Fatal("saved intent discarded, retried, or lost its deadline", got.State, err)
				}
			})
		}
	}
}
