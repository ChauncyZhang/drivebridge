package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type deferredRecoveryWorker struct {
	recoveryProofWorker
	err   error
	reads int
}

func (w *deferredRecoveryWorker) CompletedRecoveryAI(context.Context, model.MountID, string) (model.AICompletedRecovery, error) {
	w.reads++
	return w.proof, w.err
}

func (w *deferredRecoveryWorker) AIRecoveryProgress(context.Context, model.AIExpected) (model.AIRecoveryProgress, error) {
	return model.AIRecoveryProgress{Done: true}, nil
}

func TestExpiredRecoveryWaitObservesOriginalReceiptAcrossRestartWithoutNewBudget(t *testing.T) {
	for _, scenario := range []string{"unknown", "worker_unavailable", "mismatched", "ai_off", "missing_deadline", "canceled_after_admission"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			r, task, scope := waitingFixture(t)
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts, s.LearnRules = "auto", 1, []model.MountID{task.Target.MountID}, false
			s.Budgets.DailyCalls, s.Budgets.CycleCalls = 1, 1
			finishFixtureCalls(t, r, task, 1, s.Budgets, time.Now())
			task.State, task.VerifyUntil = "verifying_recovery", time.Now().Add(-time.Minute)
			task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: task.Capture.Expected, Action: model.AIRecoveryAction{DescriptorID: "resume_dependency", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: task.Target.EntryID}}}
			task.Recovery.ActionHash = RecoveryHash(*task.Recovery)
			proof := model.AICompletedRecovery{ActionID: task.Recovery.ActionID, DescriptorID: task.Recovery.Action.DescriptorID, DescriptorVersion: 1, Expected: task.Recovery.Expected, BeforeEvidenceHash: task.Recovery.Expected.InputHash, AfterEvidenceHash: "original-job-independent-f3", Outcome: "completed", CompletedAt: time.Now()}
			proof.VerificationHash = hashJSON([]any{task.Recovery.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
			w := &deferredRecoveryWorker{err: model.ErrUnknownResult}
			switch scenario {
			case "worker_unavailable":
				w.err = errors.New("controlled worker unavailable")
			case "mismatched":
				w.err, w.proof = nil, proof
				w.proof.ActionID = uuid.NewString()
			case "ai_off":
				s.Mode, s.PolicyRevision = "off", 2
			case "missing_deadline":
				task.VerifyUntil = time.Time{}
			case "canceled_after_admission":
				task.CancellationRequested = true
			}
			p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			pending, err := p.Process(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			if pending.State != "waiting_condition" || pending.Wait == nil || pending.Wait.Condition.Event != "receipt_observation" || pending.Wait.ResumeState != "verifying_recovery" || !PassiveReceipt(pending) {
				t.Fatal("expired original request became a manual dead end", pending.State, pending.LastError)
			}
			pending, err = r.SaveTask(ctx, pending)
			if err != nil {
				t.Fatal(err)
			}
			dir := r.dir
			if err = r.Close(); err != nil {
				t.Fatal(err)
			}
			r, err = OpenRepository(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			p.Repository = r
			candidates, err := r.ObservationCandidates(ctx, scope, time.Now(), 8)
			if err != nil || len(candidates) != 1 || candidates[0].ID != task.ID {
				t.Fatal("restart lost original readonly observation", candidates, err)
			}
			w.err, w.proof = nil, proof
			event := WakeEvent{Scope: scope, TaskID: pending.ID, TaskRevision: pending.Revision, OwnerKey: pending.OwnerKey, Kind: "receipt_observation", MountRunning: true, Mode: s.Mode, PolicyRevision: s.PolicyRevision, Budgets: s.Budgets}
			coordinated := r.WithBudgetAdmission(func(context.Context, CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
				t.Fatal("original receipt readback must not depend on the model ledger")
				return CoordinatedBudgetUsage{}, nil, nil, ErrRepositoryProtectionRequired
			})
			if ids, err := coordinated.WakeEligible(ctx, event, time.Now()); err != nil || len(ids) != 1 {
				t.Fatal("exhausted model budget prevented original readback", ids, err)
			}
			got, err := r.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err = p.Process(ctx, got)
			if err != nil {
				t.Fatal(err)
			}
			if got.State == "learning" {
				got, err = p.Process(ctx, got)
			}
			if err != nil || got.State != "completed" || got.CompletedRecovery == nil || got.Recovery == nil || got.Recovery.ActionID != task.Recovery.ActionID || got.CycleID != task.CycleID || got.OwnerKey != task.OwnerKey || got.CancellationRequested != task.CancellationRequested || w.applies != 0 || w.recoveries != 0 || w.reads != 2 {
				t.Fatal("delayed original proof replayed or replaced the request", got.State, err)
			}
			if _, err = r.ReserveCall(ctx, task.CycleID, "diagnose", s.Budgets, time.Now()); !errors.Is(err, ErrBudget) {
				t.Fatal("receipt observation reset original budget", err)
			}
		})
	}
}
