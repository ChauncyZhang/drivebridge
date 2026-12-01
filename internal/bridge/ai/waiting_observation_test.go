package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type externalWaitModel struct {
	calls      int
	assessment string
	stopReason *string
	err        error
	actions    []model.AIRecoveryAction
}

func TestPipelineUnknownWorkerOutcomeKeepsOriginalIntentAfterPolicyChange(t *testing.T) {
	for _, phase := range []string{"executing", "executing_recovery"} {
		t.Run(phase, func(t *testing.T) {
			r, task, scope := waitingFixture(t)
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "off", 2, []model.MountID{"mount"}
			w := &diagnosticWorker{capture: *task.Capture}
			p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			task.State = phase
			resume := "verifying"
			if phase == "executing" {
				task.Apply = &model.AIApplyRequest{RequestID: "original-request", Expected: task.Capture.Expected}
			} else {
				task.Recovery = &model.AIRecoveryRequest{ActionID: "original-action", Expected: task.Capture.Expected}
				resume = "verifying_recovery"
			}
			pending, err := p.workerError(task, errors.New("controlled connection lost after dispatch"))
			if err != nil || pending.Wait == nil || pending.Wait.ResumeState != resume || pending.State != "waiting_condition" {
				t.Fatalf("unknown request still retries execution: %+v %v", pending, err)
			}
			pending, err = r.SaveTask(context.Background(), pending)
			if err != nil {
				t.Fatal(err)
			}
			event := WakeEvent{Scope: scope, TaskID: pending.ID, TaskRevision: pending.Revision, OwnerKey: pending.OwnerKey, Kind: pending.Wait.Condition.Event, Epoch: "new-readable-evidence", Mode: "off", MountRunning: true}
			if ids, err := r.WakeEligible(context.Background(), event, time.Now()); err != nil || len(ids) != 1 {
				t.Fatal("AIoff prevented original readback", ids, err)
			}
			got, err := r.Task(context.Background(), task.ID)
			if err != nil || got.State != resume {
				t.Fatal("original operation not resumed at verification", err)
			}
			got, err = p.Process(context.Background(), got)
			if err != nil || got.State == "canceled" || got.State == "queued" || w.applies != 0 || w.recoveries != 0 || phase == "executing" && (got.Apply == nil || got.Apply.RequestID != "original-request") || phase != "executing" && (got.Recovery == nil || got.Recovery.ActionID != "original-action") {
				t.Fatalf("policy change lost original receipt: %+v %v", got, err)
			}
		})
	}
}

func TestPipelineLegacyWaitingWorkerIntentOnlyObservesAfterDisable(t *testing.T) {
	r, task, _ := waitingFixture(t)
	task.State, task.ResumeState = "waiting_worker", "executing"
	task.Apply = &model.AIApplyRequest{RequestID: "persisted-original", Expected: task.Capture.Expected}
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision = "off", 2
	w := &diagnosticWorker{}
	p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	got, err := p.Process(context.Background(), task)
	if err != nil || got.State != "verifying" || got.Apply == nil || got.Apply.RequestID != "persisted-original" || w.applies != 0 {
		t.Fatalf("persisted unknown intent lost across policy change: %+v %v", got, err)
	}
}

func (m *externalWaitModel) Decide(_ context.Context, request DecisionRequest) (model.AIResponse, Usage, error) {
	m.calls++
	assessment := m.assessment
	if assessment == "" {
		assessment = "wait_external"
	}
	return model.AIResponse{Kind: request.Kind, Assessment: assessment, StopReason: m.stopReason, Actions: m.actions, Summary: "captured condition requires recheck"}, Usage{}, m.err
}

func TestNeedsObservationDoesNotAdmitMutation(t *testing.T) {
	for _, descriptor := range []string{"retry_not_dispatched", "refresh_metadata"} {
		t.Run(descriptor, func(t *testing.T) {
			r, task, _ := waitingFixture(t)
			task.State, task.Capture.Kind, task.Capture.RemoteFresh = "recovering", model.KindDocx, true
			task.Capture.Failure = model.OnlineFailure{Cause: "connection_error", Outcome: "not_dispatched"}
			m := &externalWaitModel{assessment: "needs_observation", actions: []model.AIRecoveryAction{{DescriptorID: descriptor, DescriptorVersion: 1}}}
			w := &diagnosticWorker{capture: *task.Capture}
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{"mount"}
			p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			got, err := p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
			if descriptor == "retry_not_dispatched" {
				if got.Recovery != nil || got.State != "waiting_condition" {
					t.Fatal("needs_observation admitted a mutation", got.State)
				}
			} else if got.Recovery == nil || got.State != "executing_recovery" {
				t.Fatal("implemented readonly observation was blocked", got.State)
			}
		})
	}
}

func TestLegacyNeedsObservationDoesNotAdmitMutation(t *testing.T) {
	r, task, _ := waitingFixture(t)
	task.OwnerKey, task.State, task.Capture.Kind, task.Capture.RemoteFresh = "", "recovering", model.KindDocx, true
	task.Capture.Failure = model.OnlineFailure{Cause: "connection_error", Outcome: "not_dispatched"}
	m := &externalWaitModel{assessment: "needs_observation", actions: []model.AIRecoveryAction{{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1}}}
	w := &diagnosticWorker{capture: *task.Capture}
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{"mount"}
	p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	got, err := p.Process(context.Background(), task)
	if err != nil || got.Recovery != nil || got.State != "stopped" {
		t.Fatal("legacy task bypassed observation-only assessment", got.State, err)
	}
}

func TestPipelineObservationAssessmentsParkWithoutManualRetry(t *testing.T) {
	for _, assessment := range []string{"needs_observation", "wait_external", "unsupported"} {
		for _, phase := range []string{"diagnosing", "planning", "recovering"} {
			t.Run(assessment+"/"+phase, func(t *testing.T) {
				r, task, _ := waitingFixture(t)
				task.State, task.Capture.Kind, task.Capture.RemoteFresh = phase, model.KindDocx, true
				task.Capture.Failure.Cause = "auth_required"
				stop := "untrusted model explanation is not an event"
				m := &externalWaitModel{assessment: assessment, stopReason: &stop}
				w := &diagnosticWorker{capture: *task.Capture}
				s := config.DefaultAISettings()
				s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{"mount"}
				p := Pipeline{Repository: r, Worker: w, Model: m, CredentialEpoch: "verified-before", Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
				got, err := p.Process(context.Background(), task)
				if err != nil || w.applies != 0 || w.recoveries != 0 || m.calls != 1 {
					t.Fatal("unexpected external disposition", err)
				}
				if assessment == "unsupported" {
					if got.State != "stopped" || got.Wait != nil {
						t.Fatal("unsupported format disguised as automatic recovery", got.State)
					}
				} else if got.State != "waiting_condition" || got.Wait == nil || got.Wait.Reason != WaitCredentials || got.Wait.Condition.CredentialEpoch != "verified-before" {
					t.Fatalf("external condition required manual retry or lost login baseline: %+v", got)
				}
			})
		}
	}
}

func TestVerifiedCredentialWakeRequiresNewBoundSignal(t *testing.T) {
	for _, reason := range []WaitReason{WaitCredentials, WaitPermission, WaitObservation} {
		t.Run(string(reason), func(t *testing.T) {
			r, task, scope := waitingFixture(t)
			now := time.Now().UTC()
			task = saveWaitingFixture(t, r, task, reason, ResumeCondition{Event: "capture_changed", Epoch: CaptureEpoch(*task.Capture), CredentialEpoch: "verified-old"}, now)
			event := WakeEvent{Scope: scope, OwnerKey: task.OwnerKey, TaskID: task.ID, TaskRevision: task.Revision, Kind: "credentials_changed", CredentialEpoch: "verified-old", Mode: "auto", MountRunning: true, Budgets: config.DefaultAISettings().Budgets}
			if ids, err := r.WakeEligible(context.Background(), event, now); err != nil || len(ids) != 0 {
				t.Fatal("same verified login woke a task", err)
			}
			event.CredentialEpoch = "unobserved"
			if ids, err := r.WakeEligible(context.Background(), event, now); err != nil || len(ids) != 0 {
				t.Fatal("missing credential marker was treated as a successful login", ids, err)
			}
			event.CredentialEpoch = "verified-new"
			ids, err := r.WakeEligible(context.Background(), event, now)
			want := 1
			if reason == WaitObservation {
				want = 0
			}
			if err != nil || len(ids) != want {
				t.Fatal("verified credentials did not respect the original reason", ids, err)
			}
		})
	}
}

func TestMidPhaseWorkerRecoveryCanResumeWithIdenticalCapture(t *testing.T) {
	r, task, scope := waitingFixture(t)
	p := Pipeline{}
	waiting, err := p.workerError(task, errors.New("controlled IPC outage"))
	if err != nil || waiting.Wait == nil || waiting.Wait.Condition.Event != "worker_available" {
		t.Fatal("worker recovery still depends on changed document facts", waiting.State, err)
	}
	waiting, err = r.SaveTask(context.Background(), waiting)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := r.WakeEligible(context.Background(), WakeEvent{Scope: scope, OwnerKey: waiting.OwnerKey, TaskID: waiting.ID, TaskRevision: waiting.Revision, Kind: "worker_available", Epoch: CaptureEpoch(*task.Capture), Mode: "auto", MountRunning: true, Budgets: config.DefaultAISettings().Budgets}, time.Now())
	if err != nil || len(ids) != 1 {
		t.Fatal("authenticated worker recovery did not resume the original cycle", ids, err)
	}
}

func TestModelServiceRecoveryWaitRetainsCycleAndCallBudget(t *testing.T) {
	r, task, scope := waitingFixture(t)
	task.Capture.Kind, task.Capture.RemoteFresh = model.KindDocx, true
	m := &externalWaitModel{err: &Error{Code: "transport_error", HTTPStatus: 503}}
	w := &diagnosticWorker{capture: *task.Capture}
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts, s.Budgets.CycleCalls = "auto", 1, []model.MountID{"mount"}, 2
	p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	for attempt := 0; attempt < 2; attempt++ {
		got, err := p.Process(context.Background(), task)
		if err != nil || got.Wait == nil || got.State != "waiting_condition" || got.Wait.Condition.Event != "model_retry_after" || !got.Wait.Condition.NotBefore.After(time.Now()) {
			t.Fatal("transient model outage became a manual stop or immediate retry", got.State, err)
		}
		got, err = r.SaveTask(context.Background(), got)
		if err != nil {
			t.Fatal(err)
		}
		event := WakeEvent{Scope: scope, Kind: "model_retry_after", Mode: "auto", MountRunning: true, Budgets: s.Budgets}
		if ids, err := r.WakeEligible(context.Background(), event, got.Wait.Condition.NotBefore.Add(-time.Second)); err != nil || len(ids) != 0 {
			t.Fatal("service retry bypassed backoff", ids, err)
		}
		ids, err := r.WakeEligible(context.Background(), event, got.Wait.Condition.NotBefore)
		if err != nil {
			t.Fatal(err)
		}
		task, err = r.Task(context.Background(), task.ID)
		if err != nil || task.CycleID != got.CycleID {
			t.Fatal("service retry changed budget owner", err)
		}
		if attempt == 0 {
			if len(ids) != 1 || task.State != "queued" {
				t.Fatal("service recovery did not resume autonomously", ids, task.State)
			}
			task, err = p.Process(context.Background(), task)
			if err != nil {
				t.Fatal(err)
			}
		} else if len(ids) != 0 || task.Wait == nil || task.Wait.Reason != WaitCycleBudget || task.BudgetStop == nil || task.BudgetStop.Used != 2 {
			t.Fatal("exhausted service retry budget was reset or mislabeled", ids, task.State)
		}
	}
	if m.calls != 2 || w.applies != 0 || w.recoveries != 0 {
		t.Fatal("model service recovery replayed or exceeded its budget", m.calls)
	}
}

func TestCaptureEpochIgnoresRetryClockButTracksActualEvidence(t *testing.T) {
	for _, domain := range []string{"directory", "binary", "namespace", "document"} {
		t.Run(domain, func(t *testing.T) {
			c := model.AICapture{Kind: model.KindFolder, Expected: model.AIExpected{Generation: 1, IdentityDigest: "binding", InputHash: "original"}, Failure: model.OnlineFailure{ID: "first", Cause: "api_error_unknown", APICode: "1061007", Outcome: "not_dispatched"}, Sources: []model.AISource{{Ref: "metadata", SHA256: "stable-facts"}}}
			if domain != "directory" {
				c.Kind, c.RecoveryDomain = model.KindFile, domain
			}
			if domain == "document" {
				c.Kind, c.RecoveryDomain = model.KindDocx, ""
			}
			original := CaptureEpoch(c)
			c.Failure.ID, c.Failure.At, c.Failure.RetryAfterSeconds = "another-request", time.Now(), 45
			if domain != "document" {
				c.Expected.InputHash = "volatile-journal-hash"
			}
			if CaptureEpoch(c) != original {
				t.Fatal("retry bookkeeping bought another model diagnosis")
			}
			c.Failure.APICode = "other-observed-code"
			if CaptureEpoch(c) == original {
				t.Fatal("actual changed cause was invisible")
			}
		})
	}
}

func TestPipelineExternalWaitRequiresChangedObjectEvidence(t *testing.T) {
	for _, tt := range []struct {
		cause  string
		reason WaitReason
	}{{"auth_required", WaitCredentials}, {"permission_denied", WaitPermission}, {"connection_error", WaitService}, {"transport_error", WaitService}, {"tls_error", WaitService}, {"unknown_result", WaitObservation}} {
		t.Run(tt.cause, func(t *testing.T) {
			r, task, scope := waitingFixture(t)
			ctx, now := context.Background(), time.Now().UTC()
			task.Capture.Kind, task.Capture.RemoteFresh = model.KindDocx, true
			task.Capture.Failure = model.OnlineFailure{Cause: tt.cause, Outcome: "not_dispatched"}
			w, m := &diagnosticWorker{capture: *task.Capture}, &externalWaitModel{}
			s := config.DefaultAISettings()
			s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{"mount"}
			p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
			next, err := p.Process(ctx, task)
			if err != nil || next.State != "waiting_condition" || next.Wait == nil || next.Wait.Reason != tt.reason || next.CycleID != task.CycleID || m.calls != 1 {
				t.Fatalf("external condition still requires manual restart: %+v %v", next, err)
			}
			next, err = r.SaveTask(ctx, next)
			if err != nil {
				t.Fatal(err)
			}
			event := WakeEvent{Scope: scope, OwnerKey: next.OwnerKey, TaskID: next.ID, TaskRevision: next.Revision, Kind: "capture_changed", Epoch: CaptureEpoch(w.capture), Mode: "auto", MountRunning: true, Budgets: s.Budgets}
			if ids, err := r.WakeEligible(ctx, event, now); err != nil || len(ids) != 0 {
				t.Fatal("unchanged failure repeated the model call", err)
			}
			w.capture.Expected.InputHash = "new-version-bound-input"
			event.Epoch, event.OwnerKey = CaptureEpoch(w.capture), "another-object"
			if ids, err := r.WakeEligible(ctx, event, now); err != nil || len(ids) != 0 {
				t.Fatal("one object's observation woke another owner", err)
			}
			event.OwnerKey = next.OwnerKey
			if ids, err := r.WakeEligible(ctx, event, now); err != nil || len(ids) != 1 || ids[0] != task.ID || w.applies != 0 || w.recoveries != 0 {
				t.Fatal("fresh same-owner evidence did not resume without execution", ids, err)
			}
		})
	}
}

func TestPipelineCooldownWaitConsumesNoModelCall(t *testing.T) {
	r, task, _ := waitingFixture(t)
	capture := *task.Capture
	capture.Kind = model.KindDocx
	capture.Failure = model.OnlineFailure{Cause: "rate_limited", Outcome: "not_dispatched", At: time.Now().UTC(), RetryAfterSeconds: 3600}
	task.State, task.Capture = "queued", nil
	w, m := &diagnosticWorker{capture: capture}, &externalWaitModel{}
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{"mount"}
	p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	next, err := p.Process(context.Background(), task)
	if err != nil || next.State != "waiting_condition" || next.Wait == nil || next.Wait.Condition.Event != "cooldown_elapsed" || next.Wait.Condition.NotBefore.Before(capture.Failure.At.Add(time.Hour)) || m.calls != 0 || w.applies != 0 {
		t.Fatalf("server cooldown invoked AI or needed manual retry: %+v %v", next, err)
	}
}

func TestCreationMismatchWaitResumesOnlyForNewOriginalEvidence(t *testing.T) {
	r, task, scope := waitingFixture(t)
	ctx, now := t.Context(), time.Now().UTC()
	capture := *task.Capture
	capture.Kind = model.KindDocx
	capture.Failure = model.OnlineFailure{Cause: "content_mismatch", Operation: "create", Phase: "readback", Outcome: "dispatched_unconfirmed"}
	w, client := &diagnosticWorker{capture: capture}, &externalWaitModel{}
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{scope.MountID}
	task.Capture = &capture
	p := Pipeline{Repository: r, Worker: w, Model: client, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	paused, err := p.Process(ctx, task)
	if err != nil || paused.State != "waiting_condition" || paused.Wait.ResumeState != "queued" {
		t.Fatal("original task did not enter readback wait", paused.State, err)
	}
	paused, err = r.SaveTask(ctx, paused)
	if err != nil {
		t.Fatal(err)
	}
	event := WakeEvent{Scope: scope, OwnerKey: paused.OwnerKey, TaskID: paused.ID, TaskRevision: paused.Revision,
		Kind: "capture_changed", Epoch: CaptureEpoch(w.capture), Mode: "auto", MountRunning: true, Budgets: s.Budgets}
	if ids, err := r.WakeEligible(ctx, event, now); err != nil || len(ids) != 0 {
		t.Fatal("the same evidence woke the request", ids, err)
	}
	w.capture.Sources = append(w.capture.Sources, model.AISource{Ref: "base", SHA256: "newly-verified-baseline", Complete: true})
	event.Epoch = CaptureEpoch(w.capture)
	if ids, err := r.WakeEligible(ctx, event, now); err != nil || len(ids) != 1 || ids[0] != task.ID {
		t.Fatal("new evidence failed to wake the original task", ids, err)
	}
	original, err := r.Task(ctx, task.ID)
	if err != nil || original.State != "queued" || original.CycleID != task.CycleID {
		t.Fatal("wake changed the original task or its budget cycle", original.State, err)
	}
	next, err := p.Process(ctx, original)
	if err != nil || next.State != "diagnosing" || client.calls != 0 || w.applies != 0 || w.recoveries != 0 {
		t.Fatal("fresh evidence failed to reenter normal planning without dispatch", next.State, err)
	}
}

func TestPipelineCooldownMaximumRetryAfterCannotOverflow(t *testing.T) {
	r, task, _ := waitingFixture(t)
	capture := *task.Capture
	capture.Kind = model.KindDocx
	// online.Capture rounds the maximum time.Duration up to these seconds.
	capture.Failure = model.OnlineFailure{Cause: "rate_limited", Outcome: "not_dispatched", At: time.Now().UTC(), RetryAfterSeconds: 9223372037}
	task.State, task.Capture = "queued", nil
	w, m := &diagnosticWorker{capture: capture}, &externalWaitModel{}
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{"mount"}
	p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	got, err := p.Process(context.Background(), task)
	if err != nil || got.Wait == nil || got.State != "waiting_condition" || !got.Wait.Condition.NotBefore.After(capture.Failure.At.Add(24*time.Hour)) || m.calls != 0 {
		t.Fatal("retry duration overflow bypassed the server cooldown", got.State, err)
	}
}

func TestPipelineCooldownArrivingDuringDiagnosisConsumesNoCall(t *testing.T) {
	r, task, _ := waitingFixture(t)
	task.Capture.Kind = model.KindDocx
	w := &diagnosticWorker{capture: *task.Capture}
	w.capture.Failure = model.OnlineFailure{Cause: "rate_limited", At: time.Now().UTC(), RetryAfterSeconds: 3600}
	m := &externalWaitModel{}
	s := config.DefaultAISettings()
	s.Mode, s.PolicyRevision, s.AllowedMounts = "auto", 1, []model.MountID{"mount"}
	p := Pipeline{Repository: r, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	got, err := p.Process(context.Background(), task)
	if err != nil || got.State != "waiting_condition" || got.Wait == nil || got.Wait.Condition.Event != "cooldown_elapsed" || m.calls != 0 {
		t.Fatal("fresh cooldown was ignored during diagnosis", got.State, m.calls, err)
	}
}

func TestObservationCandidatesAreFairBoundedAndRetainCAS(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	ctx, now := context.Background(), time.Now().UTC()
	if _, err := r.AcceptFailurePage(ctx, scope, intakeFixturePage(scope, 5), 20); err != nil {
		t.Fatal(err)
	}
	tasks, err := r.Tasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]uint64{}
	for _, task := range tasks {
		task.State = "diagnosing"
		task = saveWaitingFixture(t, r, task, WaitObservation, ResumeCondition{Event: "capture_changed", Epoch: "old"}, now)
		versions[task.ID] = task.Revision
	}
	seen := map[string]bool{}
	for _, want := range []int{2, 2, 1, 0} {
		got, err := r.ObservationCandidates(ctx, scope, now, 2)
		if err != nil || len(got) != want {
			t.Fatalf("incorrect bounded rotation: %d %v", len(got), err)
		}
		for _, task := range got {
			if seen[task.ID] || versions[task.ID] != task.Revision {
				t.Fatal("duplicate claim or task CAS changed")
			}
			seen[task.ID] = true
		}
	}
	other := scope
	other.IdentityHash = "different-account"
	if got, err := r.ObservationCandidates(ctx, other, now.Add(time.Minute), 8); err != nil || len(got) != 0 {
		t.Fatal("cross-account observation admitted", err)
	}
	if got, err := r.ObservationCandidates(ctx, scope, now.Add(time.Minute), 8); err != nil || len(got) != 5 {
		t.Fatal("observation checkpoints prevented later recheck", err)
	}
}

func TestObservationWakeRejectsStaleTaskRevision(t *testing.T) {
	r, task, scope := waitingFixture(t)
	now := time.Now().UTC()
	task = saveWaitingFixture(t, r, task, WaitObservation, ResumeCondition{Event: "capture_changed", Epoch: "original"}, now)
	event := WakeEvent{Scope: scope, OwnerKey: task.OwnerKey, TaskID: task.ID, TaskRevision: task.Revision, Kind: "capture_changed", Epoch: "changed", Mode: "auto", MountRunning: true, Budgets: config.DefaultAISettings().Budgets}
	task.Summary = "newer user-visible diagnosis"
	if _, err := r.SaveTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	if ids, err := r.WakeEligible(context.Background(), event, now); err != nil || len(ids) != 0 {
		t.Fatal("stale observation overrode newer task state", ids, err)
	}
}

func TestObservationCandidatesExcludeCancellationFutureAndBudgetWaits(t *testing.T) {
	for _, condition := range []string{"cancel", "future", "budget", "wrong_owner"} {
		t.Run(condition, func(t *testing.T) {
			r, task, scope := waitingFixture(t)
			now := time.Now().UTC()
			task = waitForObservation(task, WaitObservation, now)
			switch condition {
			case "cancel":
				task.CancellationRequested = true
			case "future":
				task.Wait.Condition.NotBefore = now.Add(time.Hour)
			case "budget":
				task.Wait.Condition.Event = "day_boundary"
			case "wrong_owner":
				task.Wait.OwnerKey = "other-object"
			}
			if _, err := r.SaveTask(context.Background(), task); err != nil {
				t.Fatal(err)
			}
			if got, err := r.ObservationCandidates(context.Background(), scope, now, 8); err != nil || len(got) != 0 {
				t.Fatal("ineligible wait was probed", got, err)
			}
		})
	}
}
