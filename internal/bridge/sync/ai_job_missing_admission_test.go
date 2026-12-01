package syncer

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

// Delegate all production behavior to the actual engine; only the authenticated
// transport is omitted. No model is supplied: an accidental call fails the test.
type admissionPipelineWorker struct{ *Engine }

func (w admissionPipelineWorker) ValidateAI(ctx context.Context, r model.AIPlanRequest) (model.AIValidation, error) {
	return w.ValidateAIPlan(ctx, r)
}
func (w admissionPipelineWorker) ApplyAI(ctx context.Context, r model.AIApplyRequest) (model.AIApplyReceipt, error) {
	return w.ApplyAIPlan(ctx, r)
}
func (w admissionPipelineWorker) CompletedAI(ctx context.Context, _ model.MountID, id string) (model.AICompletedRepair, error) {
	return w.CompletedAIRepair(ctx, id)
}
func (w admissionPipelineWorker) AIRecoveryActions(context.Context, model.MountID) ([]ai.ActionDescriptor, error) {
	return w.AIRecoveryDescriptors(), nil
}
func (w admissionPipelineWorker) RecoverAI(ctx context.Context, r model.AIRecoveryRequest) (model.AIActionResult, error) {
	return w.ExecuteAIRecovery(ctx, r)
}
func (w admissionPipelineWorker) CompletedRecoveryAI(ctx context.Context, _ model.MountID, id string) (model.AICompletedRecovery, error) {
	return w.AIRecoveryReceipt(ctx, id)
}

func TestMissingWorkerAdmissionContinuesSamePipelineRequestAndBudget(t *testing.T) {
	s, e, source, en := setup(t, model.KindDocx)
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha recovered\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Prepare(bg, job.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.PauseJob(bg, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(en.MountID)
	settings.LearnRules = false
	settings.Budgets.DailyCalls, settings.Budgets.CycleCalls = 1, 1
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	target := model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID}
	capture, err := e.CaptureAI(bg, target)
	if err != nil {
		t.Fatal(err)
	}
	r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	r.ActionHash = ai.RecoveryHash(r)
	repo, err := ai.OpenRepository(filepath.Join(source.directory, "controlled-manager"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	task, err := repo.Enqueue(bg, target, "permission_denied", capture.Expected.InputHash)
	if err != nil {
		t.Fatal(err)
	}
	task.State, task.Capture, task.Recovery, task.CycleID = "verifying_recovery", &capture, &r, "controlled-original-cycle"
	task.VerifyUntil = time.Now().Add(-time.Minute)
	task, err = repo.SaveTask(bg, task)
	if err != nil {
		t.Fatal(err)
	}
	call, err := repo.ReserveCall(bg, task.CycleID, "diagnose", settings.Budgets, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.FinishCall(bg, call, ai.Usage{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	p := ai.Pipeline{Repository: repo, Worker: admissionPipelineWorker{e}, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
	next, err := p.Process(bg, task) // Original request never reached this worker.
	if err != nil || next.State != "executing_recovery" || next.Recovery == nil || *next.Recovery != r || next.CycleID != task.CycleID {
		t.Fatal("missing admission stranded or replaced original request", next.State, err)
	}
	if _, err = s.AIRecoveryIntent(bg, r.ActionID); err == nil || source.writes != 0 {
		t.Fatal("absence check executed the action", err, source.writes)
	}
	next, err = repo.SaveTask(bg, next)
	if err != nil {
		t.Fatal(err)
	}
	next, err = p.Process(bg, next)
	if err != nil || next.State != "verifying_recovery" || source.writes != 0 {
		t.Fatal("same original admission failed", next.State, err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	next, err = p.Process(bg, next)
	if err != nil || next.State != "completed" || next.CompletedRecovery == nil || !ai.RecoveryReceiptMatches(r, *next.CompletedRecovery) || source.writes != 1 {
		t.Fatal("original F3 missing or duplicated write", next.State, err, source.writes)
	}
	next, err = repo.SaveTask(bg, next)
	if err != nil || next.State != "completed" || next.CycleID != task.CycleID || next.Recovery == nil || next.Recovery.ActionID != r.ActionID {
		t.Fatal(next.State, err)
	}
	if due, err := repo.DueTasks(bg, time.Now(), 1); err != nil || len(due) != 0 {
		t.Fatal("completed recovery remains runnable", due, err)
	}
	if _, err = repo.ReserveCall(bg, task.CycleID, "diagnose", settings.Budgets, time.Now()); !errors.Is(err, ai.ErrBudget) {
		t.Fatal("recovery reset exhausted original budget", err)
	}
}
