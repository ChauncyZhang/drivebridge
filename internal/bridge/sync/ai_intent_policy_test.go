package syncer

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestSavedExecutingReadPolicyChangeRetainsAcceptedIntentAndReadDeadline(t *testing.T) {
	f := newAIReadRecheckFixture(t)
	f.task.State = "executing_recovery"
	f.source.readErr = nil
	f.settings.PolicyRevision++
	deadline := time.Now().Add(time.Hour).UTC()
	if err := f.s.FinishAIRecovery(bg, f.request.ActionID, model.AIActionResult{ActionID: f.request.ActionID, Outcome: "unknown", RetryAt: deadline}, nil); err != nil {
		t.Fatal(err)
	}
	before := f.source.reads
	p := f.pipeline()
	next, err := p.Process(bg, f.task)
	if err != nil || next.State != "verifying_recovery" || next.Recovery == nil || *next.Recovery != f.request || next.Capture != f.task.Capture || f.source.reads != before {
		t.Fatal("raw execution lost the old request or recaptured early", next.State, err)
	}
	next, err = f.repo.SaveTask(bg, next)
	if err != nil {
		t.Fatal(err)
	}
	next, err = p.Process(bg, next)
	if err != nil || !next.NextAt.Equal(deadline) || next.Recovery == nil || *next.Recovery != f.request || f.source.reads != before || f.source.writes != 0 {
		t.Fatal("policy normalization bypassed original read cooldown", next.NextAt, deadline, err)
	}
}

func TestConfirmedReadAfterDisableDoesNotCompleteBlockedOriginalFailure(t *testing.T) {
	for _, scenario := range []string{"off", "review", "revoked_mount", "canceled", "off_then_auto"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAIReadRecheckFixture(t)
			f.source.readErr = nil
			capture, err := f.e.CaptureAI(bg, f.request.Expected.Target)
			if err != nil {
				t.Fatal(err)
			}
			r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: f.task.Target.EntryID}}}
			r.ActionHash = ai.RecoveryHash(r)
			if result, err := f.e.ExecuteAIRecovery(bg, r); err != nil || result.Outcome != "completed" {
				t.Fatal("confirmed read fixture missing", result, err)
			}
			f.task.Recovery, f.task.Capture = &r, &capture
			switch scenario {
			case "off", "off_then_auto":
				f.settings.Mode = "off"
			case "review":
				f.settings.Mode = "review"
			case "revoked_mount":
				f.settings.AllowedMounts = nil
			case "canceled":
				f.task.CancellationRequested = true
			}
			reads := f.source.reads
			p := f.pipeline()
			next, err := p.Process(bg, f.task)
			want := "waiting_condition"
			if scenario == "canceled" {
				want = "canceled"
			}
			if err != nil || next.State != want || next.CompletedRecovery == nil || !ai.RecoveryReceiptMatches(r, *next.CompletedRecovery) || next.Recovery == nil || *next.Recovery != r || next.Resolution != nil || f.source.reads != reads || f.source.writes != 0 {
				t.Fatal("read receipt falsely completed original failure after disable", scenario, next.State, err)
			}
			journal, err := f.s.Journal(bg, f.task.Target.JobID)
			if err != nil || journal.Job.State != model.StatusBlocked {
				t.Fatal("fixture original job unexpectedly finished", err)
			}
			if scenario != "off_then_auto" {
				return
			}
			next, err = f.repo.SaveTask(bg, next)
			if err != nil {
				t.Fatal(err)
			}
			f.settings.Mode = "auto"
			f.settings.PolicyRevision++
			ids, err := f.repo.WakeEligible(bg, ai.WakeEvent{Scope: f.scope, TaskID: next.ID, TaskRevision: next.Revision, OwnerKey: next.OwnerKey, Kind: "receipt_observation", MountRunning: true, Mode: "auto", PolicyRevision: f.settings.PolicyRevision, Budgets: f.settings.Budgets}, time.Now())
			if err != nil || len(ids) != 1 {
				t.Fatal("enable lost original read/progress phase", ids, err)
			}
			next, err = f.repo.Task(bg, next.ID)
			if err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "executing_recovery" || next.Recovery == nil || next.Recovery.Action.DescriptorID != "retry_not_dispatched" || next.CycleID != f.task.CycleID || next.OwnerKey != f.task.OwnerKey {
				t.Fatal("original task did not resume after enabling", next.State, err)
			}
		})
	}
}
