package manager

import (
	"context"
	"runtime"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
)

type AIEvaluationPreflight struct {
	SchemaVersion int             `json:"schema_version"`
	Platform      string          `json:"platform"`
	SourceCommit  string          `json:"source_commit"`
	RequiredRuns  int             `json:"required_runs"`
	State         string          `json:"state"`
	Ready         bool            `json:"ready"`
	Budget        *ai.BudgetUsage `json:"budget,omitempty"`
}

// PreflightAIEvaluation checks the existing runner and native worker. It does
// not create a journal, provision a fixture, or reserve a model call.
func (m *Manager) PreflightAIEvaluation(ctx context.Context, manifestPath, source string) (AIEvaluationPreflight, error) {
	out := AIEvaluationPreflight{SchemaVersion: 1, Platform: runtime.GOOS, SourceCommit: source}
	if !evaluationHash(source, 20) && !evaluationHash(source, 32) {
		return out, ErrConfig
	}
	manifest, _, err := loadEvaluationManifest(manifestPath)
	if err != nil {
		return out, err
	}
	out.RequiredRuns = len(ai.RequiredAutonomyRuns(manifest))
	account, err := m.evaluationAccount(ctx)
	if err != nil {
		return out, err
	}
	runner, runnerKey, err := m.readAIEndpoint(ctx)
	out.State = "runner_unavailable"
	if err != nil {
		return out, ctx.Err()
	}
	var build string
	out.State = "runner_build_unavailable"
	if err := callEndpoint(ctx, runner, runnerKey, "/evaluation-build", nil, &build); err != nil {
		return out, ctx.Err()
	}
	out.State = "runner_source_mismatch"
	if build != source {
		return out, nil
	}
	var budget ai.BudgetUsage
	out.State = "budget_unavailable"
	if err := callEndpoint(ctx, runner, runnerKey, "/budget-usage", nil, &budget); err != nil {
		return out, ctx.Err()
	}
	out.State = "budget_unverified"
	if !validEvaluationBudget(budget, nil, time.Now()) {
		return out, nil
	}
	out.Budget = &budget
	out.State = "waiting_daily_budget"
	if budget.Remaining == 0 {
		return out, nil
	}
	out.State = "worker_unavailable"
	worker, workerKey, err := m.readEndpoint(account.Mount.ID)
	if err != nil {
		return out, ctx.Err()
	}
	out.State = "native_mount_unverified"
	if _, err := readEvaluationNativeMount(ctx, worker, workerKey, build, evaluationAccountSHA256(account), runtime.GOOS); err != nil {
		return out, ctx.Err()
	}
	out.State = "runtime_changed"
	currentRunner, currentRunnerKey, err := m.readAIEndpoint(ctx)
	if err != nil || currentRunner != runner || currentRunnerKey != runnerKey {
		return out, ctx.Err()
	}
	currentWorker, currentWorkerKey, err := m.readEndpoint(account.Mount.ID)
	if err != nil || currentWorker != worker || currentWorkerKey != workerKey {
		return out, ctx.Err()
	}
	out.State, out.Ready = "ready_for_fixture", true
	return out, nil
}
