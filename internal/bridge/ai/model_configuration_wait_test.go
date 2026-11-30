package ai

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func modelConfigurationSettings() config.AISettings {
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{"mount"}
	s.Endpoint, s.Model, s.SecretRef = "https://example.invalid/v1/responses", "controlled", "local:original-reference"
	return s
}

func TestModelConfigurationEpochIgnoresOrdinarySettingsAndContainsNoReference(t *testing.T) {
	s := modelConfigurationSettings()
	epoch := ModelConfigurationEpoch(s)
	if len(epoch) != 64 || strings.Contains(epoch, s.SecretRef) {
		t.Fatal("configuration signal exposed a credential reference")
	}
	s.Revision, s.PolicyRevision, s.Budgets.DailyCalls, s.Mode = 900, 901, 500, "diagnose"
	s.Endpoint = "https://example.invalid/v1/"
	if ModelConfigurationEpoch(s) != epoch {
		t.Fatal("ordinary revision or equivalent URL triggered a retry")
	}
	for _, field := range []string{"endpoint", "model", "secret"} {
		changed := s
		switch field {
		case "endpoint":
			changed.Endpoint = "https://other.example.invalid/v1/responses"
		case "model":
			changed.Model = "corrected-model"
		case "secret":
			changed.SecretRef = "local:replacement-reference"
		}
		if ModelConfigurationEpoch(changed) == epoch {
			t.Fatal("actual configuration correction invisible", field)
		}
	}
}

func TestPipelineModelConfigurationErrorsWaitForActualCorrection(t *testing.T) {
	for _, problem := range []*Error{{Code: "credential_unavailable"}, {Code: "invalid_configuration"}, {Code: "upstream_error", HTTPStatus: 400}, {Code: "unauthorized", HTTPStatus: 401}, {Code: "permission_denied", HTTPStatus: 403}, {Code: "unsupported_endpoint", HTTPStatus: 404}, {Code: "unsupported_stream"}, {Code: "probe_echo_mismatch"}, {Code: "probe_patch_mismatch"}} {
		t.Run(fmt.Sprintf("%s_%d", problem.Code, problem.HTTPStatus), func(t *testing.T) {
			r, task, scope := waitingFixture(t)
			s := modelConfigurationSettings()
			task.Capture.Kind, task.Capture.RemoteFresh = model.KindDocx, true
			w := &diagnosticWorker{capture: *task.Capture}
			m := &externalWaitModel{err: problem}
			p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil || got.State != "waiting_condition" || got.Wait == nil || got.Wait.Reason != WaitAIConfiguration || got.Wait.Condition.Event != "model_configuration_changed" || got.Wait.Condition.Epoch != ModelConfigurationEpoch(s) || m.calls != 1 {
				t.Fatalf("configuration error still needs individual retry: %+v %v", got, err)
			}
			got, err = r.SaveTask(context.Background(), got)
			if err != nil {
				t.Fatal(err)
			}
			event := WakeEvent{Scope: scope, Kind: "model_configuration_changed", Epoch: ModelConfigurationEpoch(s), ModelConfigured: true, Mode: "auto", MountRunning: true, Budgets: s.Budgets}
			if ids, err := r.WakeEligible(context.Background(), event, time.Now()); err != nil || len(ids) != 0 {
				t.Fatal("unchanged setup repeated a model call", err)
			}
			s.SecretRef = "local:corrected-reference"
			event.Epoch = ModelConfigurationEpoch(s)
			event.ModelConfigured = false
			if ids, err := r.WakeEligible(context.Background(), event, time.Now()); err != nil || len(ids) != 0 {
				t.Fatal("missing key was considered a configuration repair", err)
			}
			event.ModelConfigured = true
			if ids, err := r.WakeEligible(context.Background(), event, time.Now()); err != nil || len(ids) != 1 || ids[0] != task.ID {
				t.Fatal("corrected setup did not resume original task", ids, err)
			}
			after, err := r.Task(context.Background(), task.ID)
			if err != nil || after.CycleID != task.CycleID || after.State != "queued" || after.Capture != nil || w.applies != 0 {
				t.Fatal("configuration wake replayed or changed budget ownership", err)
			}
		})
	}
}

func TestExhaustedOutputCorrectionsWaitForModelChangeWithoutReset(t *testing.T) {
	r, task, scope := waitingFixture(t)
	s := modelConfigurationSettings()
	task.Capture.Kind, task.Capture.RemoteFresh, task.OutputCorrections = model.KindDocx, true, 2
	w := &diagnosticWorker{capture: *task.Capture}
	m := &externalWaitModel{err: &Error{Code: "invalid_output", Feedback: &model.AIValidationFeedback{Code: "invalid_json", Field: "response"}}}
	p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	got, err := p.Process(context.Background(), task)
	if err != nil || got.Wait == nil || got.Wait.Reason != WaitAIConfiguration || got.OutputCorrections != 3 || got.Apply != nil {
		t.Fatal("incompatible output became a permanent manual stop", got.State, err)
	}
	got, err = r.SaveTask(context.Background(), got)
	if err != nil {
		t.Fatal(err)
	}
	s.Model = "corrected-model"
	if ids, err := r.WakeEligible(context.Background(), WakeEvent{Scope: scope, Kind: "model_configuration_changed", Epoch: ModelConfigurationEpoch(s), ModelConfigured: true, Mode: "auto", MountRunning: true, Budgets: s.Budgets}, time.Now()); err != nil || len(ids) != 1 {
		t.Fatal("corrected model did not resume old task", ids, err)
	}
	got, err = r.Task(context.Background(), task.ID)
	if err != nil || got.OutputCorrections != 3 || got.CycleID != task.CycleID {
		t.Fatal("model replacement reset correction or budget lifetime", err)
	}
}

func TestModelConfigurationCorrectionCannotBuyCycleCalls(t *testing.T) {
	r, task, scope := waitingFixture(t)
	s := modelConfigurationSettings()
	s.Budgets.CycleCalls = 1
	finishFixtureCalls(t, r, task, 1, s.Budgets, time.Now())
	task = saveWaitingFixture(t, r, task, WaitAIConfiguration, ResumeCondition{Event: "model_configuration_changed", Epoch: ModelConfigurationEpoch(s)}, time.Now())
	s.Model = "corrected-model"
	ids, err := r.WakeEligible(context.Background(), WakeEvent{Scope: scope, Kind: "model_configuration_changed", Epoch: ModelConfigurationEpoch(s), ModelConfigured: true, Mode: "auto", MountRunning: true, Budgets: s.Budgets}, time.Now())
	if err != nil || len(ids) != 0 {
		t.Fatal("settings correction reset the cycle allowance", ids, err)
	}
	got, err := r.Task(context.Background(), task.ID)
	if err != nil || got.Wait == nil || got.Wait.Reason != WaitCycleBudget || got.BudgetStop == nil || got.BudgetStop.Used != 1 {
		t.Fatal("exhausted model configuration wait not explained as budget", err)
	}
}
