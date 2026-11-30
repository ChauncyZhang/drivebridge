package ai

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type policyRecoveryWorker struct {
	deferredRecoveryWorker
	progress model.AIRecoveryProgress
}

func (w *policyRecoveryWorker) AIRecoveryProgress(context.Context, model.AIExpected) (model.AIRecoveryProgress, error) {
	return w.progress, nil
}

func TestOriginalJobRecoveryPolicyChangeKeepsUnknownRequestAndSourceBinding(t *testing.T) {
	for _, scenario := range []string{"new_policy", "same_policy", "old_policy", "wrong_target", "wrong_identity", "wrong_generation", "wrong_policy", "invalid_hash", "off", "canceled", "cooldown"} {
		t.Run(scenario, func(t *testing.T) {
			repo, task, _ := waitingFixture(t)
			task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(time.Minute)
			task.Capture.Expected.InputHash, task.Capture.Kind = strings.Repeat("a", 64), model.KindDocx
			task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "resume_dependency", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
			task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
			original := *task.Recovery
			fresh := *task.Capture
			fresh.Expected.PolicyRevision, fresh.Expected.InputHash, fresh.Failure.Outcome = 2, strings.Repeat("b", 64), "dispatched_unconfirmed"
			w := &policyRecoveryWorker{deferredRecoveryWorker: deferredRecoveryWorker{err: model.ErrUnknownResult}, progress: model.AIRecoveryProgress{PlanKind: "recover", NextAction: "observe_pending_operation", Capture: &fresh}}
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 2, []model.MountID{task.Target.MountID}
			switch scenario {
			case "same_policy":
				s.PolicyRevision = 1
			case "old_policy":
				s.PolicyRevision = 0
			case "wrong_target":
				fresh.Expected.Target.JobID = "other-job"
			case "wrong_identity":
				fresh.Expected.IdentityDigest = "other-account"
			case "wrong_generation":
				fresh.Expected.Generation++
			case "wrong_policy":
				fresh.Expected.PolicyRevision++
			case "invalid_hash":
				task.Recovery.ActionHash = "invalid"
			case "off":
				s.Mode = "off"
			case "canceled":
				task.CancellationRequested = true
			case "cooldown":
				w.progress.RetryAt = time.Now().Add(time.Hour)
			}
			p := Pipeline{Repository: repo, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "new_policy" {
				if got.State != "executing_recovery" || got.Recovery == nil || got.Recovery.ActionID == original.ActionID || got.Recovery.Action.DescriptorID != "observe_pending_operation" || len(got.Previous) != 1 {
					t.Fatal("new policy did not use original job observation", got.State)
				}
				raw, err := repo.Artifact(context.Background(), got.Previous[0].EvidenceRefs[0])
				var archived model.AIRecoveryRequest
				if err != nil || json.Unmarshal(raw, &archived) != nil || archived != original {
					t.Fatal("unknown old intent was mutated or discarded", err)
				}
			} else if got.State != "verifying_recovery" || got.Recovery != task.Recovery || len(got.Previous) != 0 {
				t.Fatal("invalid policy/binding replaced unknown intent", scenario, got.State)
			}
			if scenario == "cooldown" && !got.NextAt.Equal(w.progress.RetryAt) {
				t.Fatal("original job cooldown shortened")
			}
			if got.CycleID != task.CycleID || got.OwnerKey != task.OwnerKey || got.OriginalFailure != task.OriginalFailure || got.CompletedRecovery != nil {
				t.Fatal("policy revalidation changed original owner or claimed completion")
			}
		})
	}
}
