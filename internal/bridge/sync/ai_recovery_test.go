package syncer

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"strings"
	"testing"
)

func TestAIRecoveryLostResponseReceipt(t *testing.T) {
	s, e, cloud, en := setup(t, model.KindDocx)
	defer s.Close()
	_ = cloud
	scope, _ := s.Scope(context.Background())
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{scope.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(context.Background(), model.AITarget{MountID: scope.MountID, EntryID: en.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}, ExpectedEffect: "fresh verified snapshot"}}
	req.ActionHash = ai.RecoveryHash(req)
	result, err := e.ExecuteAIRecovery(context.Background(), req)
	if err != nil || result.Outcome != "completed" {
		t.Fatal(result, err)
	}
	receipt, err := e.AIRecoveryReceipt(context.Background(), req.ActionID)
	if err != nil || receipt.AfterEvidenceHash == "" || receipt.ActionID != req.ActionID {
		t.Fatal(receipt, err)
	}
	again, err := e.ExecuteAIRecovery(context.Background(), req)
	if err != nil || again.Outcome != "completed" {
		t.Fatal(again, err)
	}
	duplicate := req
	duplicate.ActionID = uuid.NewString()
	duplicate.ActionHash = ai.RecoveryHash(duplicate)
	if _, err = e.ExecuteAIRecovery(bg, duplicate); err == nil {
		t.Fatal("a new action ID replayed an unchanged action/input")
	}
	req.Action.DescriptorID = "retry_not_dispatched"
	req.ActionHash = ai.RecoveryHash(req)
	if _, err = e.ExecuteAIRecovery(context.Background(), req); err == nil {
		t.Fatal("same action ID rebound")
	}
}

func TestAIRecoveryScheduledWorkNeedsReadback(t *testing.T) {
	s, e, _, en := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha resumed\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Prepare(bg, job.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.PauseJob(bg, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
		t.Fatal(err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	result, err := e.ExecuteAIRecovery(bg, req)
	if err != nil || result.Outcome != "pending" {
		t.Fatal(result, err)
	}
	if _, err = e.AIRecoveryReceipt(bg, req.ActionID); err == nil {
		t.Fatal("scheduling acknowledgment was treated as success")
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := e.AIRecoveryReceipt(bg, req.ActionID)
	if err != nil || proof.Outcome != "completed" || proof.AfterEvidenceHash == "" {
		t.Fatal(proof, err)
	}
}

func TestAIRecoveryUnknownNeverReplays(t *testing.T) {
	e, en, apply, source, _ := aiPlanFixture(t)
	defer e.store.Close()
	receipt, err := e.ApplyAIPlan(bg, apply)
	if err != nil {
		t.Fatal(err)
	}
	source.loseResponse = true
	source.applyHook = func() { source.readErr = errors.New("readback unavailable") }
	_ = e.SyncEntry(bg, en.ID)
	source.readErr = nil
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: receipt.JobID})
	if err != nil {
		t.Fatal(err)
	}
	before := source.xml
	writes := source.writes
	for _, action := range []string{"retry_not_dispatched", "observe_pending_operation"} {
		req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: action, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
		req.ActionHash = ai.RecoveryHash(req)
		_, _ = e.ExecuteAIRecovery(bg, req)
		if source.xml != before || source.writes != writes {
			t.Fatal("recovery dispatched a write")
		}
	}
}

func TestAIRecoveryCancellationIsCheckedBeforeAdmission(t *testing.T) {
	s, e, _, en := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	if err = s.CancelAIRequest(bg, req.ActionID); err != nil {
		t.Fatal(err)
	}
	if _, err = e.ExecuteAIRecovery(bg, req); err == nil {
		t.Fatal("canceled recovery executed")
	}
}
