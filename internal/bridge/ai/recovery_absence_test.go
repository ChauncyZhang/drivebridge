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
	"github.com/stretchr/testify/require"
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

func TestAIRetainedRecoveryRetirementRequiresExactCurrentProof(t *testing.T) {
	for _, scenario := range []string{"unaccepted", "unknown", "canceled", "review", "policy_changed", "generation_changed", "unconfirmed_upstream", "cooldown", "unavailable_descriptor", "accepted_during_retirement"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			repo, task, _ := waitingFixture(t)
			task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(time.Hour)
			task.Capture.Kind = model.KindFile
			task.Capture.Expected.InputHash = strings.Repeat("a", 64)
			task.Capture.Expected.Target.JobID = "original-job"
			task.Capture.Failure = model.OnlineFailure{Cause: "connection_error", Outcome: "not_dispatched"}
			request := model.AIRecoveryRequest{
				ActionID: uuid.NewString(), FailureCause: task.Capture.Failure.Cause, Expected: task.Capture.Expected,
				Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}},
			}
			request.ActionHash = request.Digest()
			task.Recovery = &request
			worker := &deferredRecoveryWorker{err: model.ErrAIReceiptAbsent}
			worker.capture = *task.Capture
			settings := config.DefaultAISettings()
			settings.Mode, settings.PolicyRevision, settings.AllowedMounts = "auto", 1, []model.MountID{task.Target.MountID}
			switch scenario {
			case "unknown":
				worker.err = model.ErrUnknownResult
			case "canceled":
				task.CancellationRequested = true
			case "review":
				settings.Mode = "review"
			case "policy_changed":
				settings.PolicyRevision++
			case "generation_changed":
				worker.capture.Expected.Generation++
			case "unconfirmed_upstream":
				worker.capture.Failure.Outcome = "dispatched_unconfirmed"
			case "cooldown":
				worker.capture.Failure.At, worker.capture.Failure.RetryAfterSeconds = time.Now(), 300
			case "unavailable_descriptor":
				worker.capabilityErr = model.ErrUnsupportedContent
			}
			retirements := 0
			pipeline := Pipeline{
				Repository: repo, Worker: worker, Settings: func(context.Context) (config.AISettings, error) { return settings, nil },
				BeforeDispatch: func(context.Context, Task) (Task, error) {
					t.Fatal("readback must not dispatch before the replacement is persisted")
					return Task{}, nil
				},
				RetireAbsentRecovery: func(_ context.Context, old model.AIRecoveryRequest) error {
					require.Equal(t, request, old)
					retirements++
					if scenario == "accepted_during_retirement" {
						return model.ErrUnknownResult
					}
					return nil
				},
			}
			got, err := pipeline.Process(ctx, task)
			require.NoError(t, err)
			require.Equal(t, task.CycleID, got.CycleID)
			require.Nil(t, got.CompletedRecovery)
			require.Zero(t, worker.recoveries)
			if scenario == "unaccepted" {
				require.Equal(t, 1, retirements)
				require.Equal(t, "executing_recovery", got.State)
				require.NotEqual(t, request.ActionID, got.Recovery.ActionID)
				replacement := *got.Recovery
				replacement.ActionID = request.ActionID
				require.Equal(t, request, replacement)
				require.Len(t, got.Previous, 1)
				require.Equal(t, retiredUnacceptedRecovery, got.Previous[0].Outcome)
				raw, err := repo.Artifact(ctx, got.Previous[0].EvidenceRefs[0])
				require.NoError(t, err)
				var archived model.AIRecoveryRequest
				require.NoError(t, json.Unmarshal(raw, &archived))
				require.Equal(t, request, archived)
				return
			}
			wantState := "verifying_recovery"
			if scenario == "canceled" {
				wantState = "canceled"
			}
			require.Equal(t, wantState, got.State)
			require.Equal(t, &request, got.Recovery)
			require.Empty(t, got.Previous)
			if scenario == "accepted_during_retirement" {
				require.Equal(t, 1, retirements)
			} else {
				require.Zero(t, retirements)
			}
			if scenario == "cooldown" {
				require.Equal(t, RetryAfterDeadline(worker.capture.Failure), got.NextAt)
			}
		})
	}
}
