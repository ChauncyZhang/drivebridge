package syncer

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIRecoveryGuardRejectionUsesDurableNotDispatchedEvidence(t *testing.T) {
	s, e, source, en := setup(t, model.KindDocx)
	en = stageContent(t, s, en, "alpha recovered\n\nbeta two\n")
	source.guardDenied = true
	if err := e.SyncEntry(bg, en.ID); err == nil || source.writes != 0 {
		t.Fatal("guard did not reject before dispatch", err, source.writes)
	}
	jobs, err := s.Pending(bg)
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	job := jobs[0]
	journal, err := s.Journal(bg, job.ID)
	if err != nil || len(journal.Operations) != 1 {
		t.Fatal("original rejection journal missing", err)
	}
	var rejected stepResult
	if json.Unmarshal(journal.Results[0], &rejected) != nil || !rejected.NotDispatched || rejected.AfterSnapshot == "" {
		t.Fatal("no durable original guard evidence")
	}
	source.guardDenied = false // The same verified account's original guard is restored.
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if capture.Failure.Outcome != "not_dispatched" {
		t.Fatal("program ignored its original durable guard rejection", capture.Failure.Outcome)
	}
	allowed := false
	for _, d := range ai.AdmissibleRecoveryDescriptors(capture, e.AIRecoveryDescriptors()) {
		allowed = allowed || d.ID == "retry_not_dispatched"
	}
	if !allowed {
		t.Fatal("proven undispatched original job cannot be automatically recovered")
	}
	r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	r.ActionHash = ai.RecoveryHash(r)
	if result, err := e.ExecuteAIRecovery(bg, r); err != nil || result.Outcome != "pending" || source.writes != 0 {
		t.Fatal("original recovery admission wrote or failed", result, err, source.writes)
	}
	if _, err = e.AIRecoveryReceipt(bg, r.ActionID); err == nil {
		t.Fatal("guard recovery admission replaced original F3")
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := e.AIRecoveryReceipt(bg, r.ActionID)
	if err != nil || !ai.RecoveryReceiptMatches(r, proof) || source.writes != 1 || !strings.Contains(source.xml, "alpha recovered") {
		t.Fatal("original undispatched job did not complete once", err, source.writes)
	}
}

func TestAIRecoveryVerifiedStepThenGuardRejectionDoesNotBecomeNeverDispatched(t *testing.T) {
	s, e, source, en := setup(t, model.KindDocx)
	source.xml += `<p id="c">gamma three</p>`
	source.revision++
	if err := e.RefreshEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	en, _ = s.Entry(bg, en.ID)
	en = stageContent(t, s, en, "alpha recovered\n\nbeta two\n\ngamma recovered\n")
	source.applyHook = func() { source.guardDenied = true }
	if err := e.SyncEntry(bg, en.ID); err == nil || source.writes != 1 {
		t.Fatal("fixture did not stop after verified first step and rejected second step", err, source.writes)
	}
	jobs, err := s.Pending(bg)
	if err != nil || len(jobs) != 1 {
		t.Fatal(jobs, err)
	}
	job := jobs[0]
	if proven, err := s.AIJobNotDispatched(bg, job.ID); err != nil || proven {
		t.Fatal("earlier successful write was relabeled as never dispatched", err)
	}
	source.guardDenied = false
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	request := func(action string, capture model.AICapture) model.AIRecoveryRequest {
		r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: action, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
		r.ActionHash = ai.RecoveryHash(r)
		return r
	}
	observe := request("observe_pending_operation", capture)
	if result, err := e.ExecuteAIRecovery(bg, observe); err != nil || result.Outcome != "completed" || source.writes != 1 {
		t.Fatal("already verified original steps cannot establish no outstanding dispatch", result, err, source.writes)
	}
	progress, err := e.AIRecoveryProgress(bg, observe.Expected)
	if err != nil || progress.Done || progress.Capture == nil || progress.NextAction != "resume_dependency" {
		t.Fatal("verified original partial job cannot continue", progress, err)
	}
	resume := request(progress.NextAction, *progress.Capture)
	if result, err := e.ExecuteAIRecovery(bg, resume); err != nil || result.Outcome != "pending" {
		t.Fatal(result, err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := e.AIRecoveryReceipt(bg, resume.ActionID)
	if err != nil || !ai.RecoveryReceiptMatches(resume, proof) || source.writes != 2 || !strings.Contains(source.xml, "gamma recovered") {
		t.Fatal("partial guard recovery replayed first step or lost final proof", err, source.writes)
	}
}
