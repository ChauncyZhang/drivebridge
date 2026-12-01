package manager

import (
	"context"
	"runtime"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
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
	configStamp, state := m.evaluationAIConfiguration(ctx, account.Mount.ID)
	if state != "" {
		out.State = state
		return out, ctx.Err()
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
	currentAccount, err := m.evaluationAccount(ctx)
	if err != nil || evaluationAccountSHA256(currentAccount) != evaluationAccountSHA256(account) {
		return out, ctx.Err()
	}
	if currentStamp, _ := m.evaluationAIConfiguration(ctx, account.Mount.ID); currentStamp != configStamp {
		out.State = "ai_settings_changed"
		return out, ctx.Err()
	}
	out.State, out.Ready = "ready_for_fixture", true
	return out, nil
}

func (m *Manager) evaluationAIConfiguration(ctx context.Context, mount model.MountID) (stamp, state string) {
	settings, err := m.loadAISettings(ctx)
	if err != nil {
		return "", "ai_settings_unavailable"
	}
	if settings.Mode != "auto" {
		return "", "ai_auto_disabled"
	}
	if !aiMountAllowed(settings, mount) {
		return "", "ai_scope_unavailable"
	}
	if settings.SecretRef == "" {
		return "", "ai_key_unavailable"
	}
	// A local file can be checked without contacting the model or prompting
	// the OS credential store attached to older configurations.
	if strings.HasPrefix(settings.SecretRef, "local:") {
		secrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
		defer secrets.Close()
		value, err := secrets.Load(ctx, settings.SecretRef)
		clear(value)
		if err != nil {
			return "", "ai_key_unavailable"
		}
	}
	return evaluationDigest(settings), ""
}
