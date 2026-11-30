package ai

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/model"
	"testing"
)

func TestRuleResolutionRequiresConfirmedMatchingJobAndPreservesHistory(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	target := model.AITarget{MountID: "mount", EntryID: "entry", JobID: "blocked", DiagnosticCycle: "original-cycle"}
	task, err := r.Enqueue(ctx, target, "unsupported_content", "input")
	if err != nil {
		t.Fatal(err)
	}
	task.State = "stopped"
	task.LastError = "budget_exhausted"
	task.BudgetStop = &BudgetLimit{Dimension: "candidate_plans", Used: 3, Limit: 3}
	task, err = r.SaveTask(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	proof := model.AIRuleResolution{Candidate: model.AIRuleRetryCandidate{MountID: "mount", EntryID: "entry", JobID: "blocked", Generation: 1, Local: "original"}}
	ids, err := r.ResolveByConfirmedRules(ctx, []model.AIRuleResolution{proof})
	if err != nil || len(ids) != 0 {
		t.Fatal("acceptance without F3 was considered complete")
	}
	proof.FinalSnapshot = "confirmed"
	wrong := proof
	wrong.Candidate.MountID = "other"
	ids, err = r.ResolveByConfirmedRules(ctx, []model.AIRuleResolution{wrong})
	if err != nil || len(ids) != 0 {
		t.Fatal("cross-mount completion")
	}
	ids, err = r.ResolveByConfirmedRules(ctx, []model.AIRuleResolution{proof})
	if err != nil || len(ids) != 1 {
		t.Fatal("confirmed completion not linked", err)
	}
	got, err := r.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "resolved_by_rule" || got.RuleResolvedFrom != "stopped" || got.RuleResolution == nil || got.LastError != "budget_exhausted" || got.CycleID != task.CycleID || got.BudgetStop.Used != 3 {
		t.Fatal("history or quota lost")
	}
	if _, err = r.SaveTask(ctx, task); err != ErrTaskChanged {
		t.Fatal("old model phase overwrote a confirmed resolution")
	}
	ids, err = r.ResolveByConfirmedRules(ctx, []model.AIRuleResolution{proof})
	if err != nil || len(ids) != 0 {
		t.Fatal("completion not idempotent")
	}
}

func TestRuleResolutionDoesNotOverrideCancellationOrNewCapture(t *testing.T) {
	for _, scenario := range []string{"canceled", "newer_capture", "accepted_ai"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			task, err := r.Enqueue(ctx, model.AITarget{MountID: "mount", EntryID: "entry", JobID: "job"}, "unsupported_content", scenario)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "canceled":
				_, err = r.Cancel(ctx, task.ID)
			case "newer_capture":
				task.Capture = &model.AICapture{Expected: model.AIExpected{Generation: 2}}
				_, err = r.SaveTask(ctx, task)
			case "accepted_ai":
				task.Apply = &model.AIApplyRequest{}
				_, err = r.SaveTask(ctx, task)
			}
			if err != nil {
				t.Fatal(err)
			}
			ids, err := r.ResolveByConfirmedRules(ctx, []model.AIRuleResolution{{Candidate: model.AIRuleRetryCandidate{MountID: "mount", EntryID: "entry", JobID: "job", Generation: 1}, FinalSnapshot: "verified"}})
			if err != nil || len(ids) != 0 {
				t.Fatal("overrode cancellation or a different accepted state", err)
			}
		})
	}
}
