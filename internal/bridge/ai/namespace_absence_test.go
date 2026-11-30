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

func TestAbsentNamespaceObservationMayOnlyResumeExactReadIntent(t *testing.T) {
	for _, scenario := range []string{"absent", "unknown", "canceled", "off", "review", "policy_changed", "not_ready", "wrong_namespace", "wrong_entry", "wrong_kind", "mixed_job", "remote_argument", "operation_argument", "bad_hash", "bad_input", "wrong_action"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
			page := intakeFixturePage(scope, 1)
			page.Items[0].Domain = "namespace"
			page.Items[0].Target.Type, page.Items[0].Target.NamespaceID, page.Items[0].Target.JobID = "namespace_op", "original-namespace", ""
			page.Items[0].Failure = model.OnlineFailure{Cause: "request_timeout", Outcome: "dispatched_unconfirmed"}
			if _, err = r.AcceptFailurePage(ctx, scope, page, 20); err != nil {
				t.Fatal(err)
			}
			task := intakeTask(t, r, "entry-1")
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts, s.Budgets.CycleCalls = "auto", 1, []model.MountID{task.Target.MountID}, 1
			finishFixtureCalls(t, r, task, 1, s.Budgets, time.Now())
			task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(time.Hour)
			task.Capture = &model.AICapture{NamespaceObservation: true, Kind: model.KindFolder, RecoveryDomain: "namespace", Expected: model.AIExpected{Target: task.Target, Generation: 1, IdentityDigest: "original-identity", InputHash: strings.Repeat("a", 64), PolicyRevision: 1}, Failure: page.Items[0].Failure}
			task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, FailureCause: task.Capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
			w := &absentAdmissionOnlyWorker{deferredRecoveryWorker{err: model.ErrAIReceiptAbsent}}
			switch scenario {
			case "unknown":
				w.err = model.ErrUnknownResult
			case "canceled":
				task.CancellationRequested = true
			case "off", "review":
				s.Mode = scenario
			case "policy_changed":
				s.PolicyRevision++
			case "not_ready":
				task.Capture.NamespaceObservation = false
			case "wrong_namespace":
				task.Recovery.Expected.Target.NamespaceID = "different-namespace"
			case "wrong_entry":
				task.Recovery.Expected.Target.EntryID = "different-entry"
			case "wrong_kind":
				task.Capture.Kind = model.KindFile
			case "mixed_job":
				task.Recovery.Expected.Target.JobID = "file-job"
			case "remote_argument":
				task.Recovery.Action.Arguments.Remote = "arbitrary-route"
			case "operation_argument":
				task.Recovery.Action.Arguments.OperationID = "arbitrary-operation"
			case "bad_input":
				task.Recovery.Expected.InputHash = "unbound"
			case "wrong_action":
				task.Recovery.Action.DescriptorID = "retry_not_dispatched"
			}
			task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
			if scenario == "bad_hash" {
				task.Recovery.ActionHash = strings.Repeat("f", 64)
			}
			p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(ctx, task)
			if err != nil || (got.State == "executing_recovery") != (scenario == "absent") {
				t.Fatal("wrong namespace absence decision", scenario, got.State, err)
			}
			if got.Recovery == nil || *got.Recovery != *task.Recovery || got.CycleID != task.CycleID || got.OwnerKey != task.OwnerKey || got.CompletedRecovery != nil || w.recoveries != 0 || w.applies != 0 {
				t.Fatal("readonly absence replaced original intent or executed an action")
			}
			if _, err = r.ReserveCall(ctx, task.CycleID, "diagnose", s.Budgets, time.Now()); !errors.Is(err, ErrBudget) {
				t.Fatal("original call budget was reset", err)
			}
		})
	}
}
