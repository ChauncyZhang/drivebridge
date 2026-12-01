package ai

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type causeBatchWorker struct {
	diagnosticWorker
	captures map[model.EntryID]model.AICapture
	reads    map[model.EntryID]int
	requests map[string]model.AIRecoveryRequest
}

func (w *causeBatchWorker) CaptureAI(_ context.Context, target model.AITarget) (model.AICapture, error) {
	w.reads[target.EntryID]++
	return w.captures[target.EntryID], nil
}

func (w *causeBatchWorker) RecoverAI(_ context.Context, req model.AIRecoveryRequest) (model.AIActionResult, error) {
	w.requests[req.ActionID] = req
	return model.AIActionResult{}, nil
}

func (w *causeBatchWorker) CompletedRecoveryAI(_ context.Context, mount model.MountID, id string) (model.AICompletedRecovery, error) {
	r, ok := w.requests[id]
	if !ok || r.Expected.Target.MountID != mount {
		return model.AICompletedRecovery{}, model.ErrUnknownResult
	}
	proof := model.AICompletedRecovery{
		ActionID: id, DescriptorID: r.Action.DescriptorID, DescriptorVersion: r.Action.DescriptorVersion,
		Expected: r.Expected, BeforeEvidenceHash: r.Expected.InputHash, AfterEvidenceHash: hashJSON(r.Expected.Target.EntryID),
		Outcome: "completed", CompletedAt: time.Now(),
	}
	proof.VerificationHash = hashJSON([]any{r.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
	return proof, nil
}

type causeBatchModel struct{ requests []DecisionRequest }

func (m *causeBatchModel) Decide(_ context.Context, request DecisionRequest) (model.AIResponse, Usage, error) {
	m.requests = append(m.requests, request)
	return model.AIResponse{Kind: request.Kind, SchemaVersion: "1", Summary: "操作超时，核验原请求结果。", Assessment: "needs_observation"}, Usage{}, nil
}

func TestTechnicalCauseDiagnosisSharedAcrossOneHundredTargets(t *testing.T) {
	ctx := context.Background()
	dir := pipelineDir(t)
	repo, err := OpenRepository(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	s := config.DefaultAISettings()
	s.Mode, s.AllowedMounts = "auto", []model.MountID{"batch-mount"}
	s.Revision, s.PolicyRevision = 1, 1
	w := &causeBatchWorker{captures: map[model.EntryID]model.AICapture{}, reads: map[model.EntryID]int{}, requests: map[string]model.AIRecoveryRequest{}}
	m := &causeBatchModel{}
	p := Pipeline{Repository: repo, Worker: w, Model: m, CredentialEpoch: "credential-epoch", Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	p.TechnicalScope = FailureScope{ConfigID: "batch-config", MountID: "batch-mount", ProfileID: "batch-profile", IdentityHash: "batch-account"}
	p.VerifyTechnicalScope = func(context.Context) bool { return true }
	var diagnosed []Task
	var readyCalls int
	p.Ready = func(context.Context, config.AISettings, string) error {
		readyCalls++
		return nil
	}
	for i := range 100 {
		target := model.AITarget{Type: "file_entry", MountID: "batch-mount", ProfileID: "batch-profile", EntryID: model.EntryID(fmt.Sprintf("file-%d", i)), JobID: model.JobID(fmt.Sprintf("job-%d", i)), DiagnosticCycle: fmt.Sprintf("cycle-%d", i)}
		failure := model.OnlineFailure{SchemaVersion: 1, ID: fmt.Sprintf("diagnostic-%d", i), Operation: "upload", Phase: "content_dispatch", Cause: "request_timeout", Outcome: "dispatched_unconfirmed", Action: "observe_only"}
		capture := model.AICapture{Kind: model.KindFile, RecoveryDomain: "binary", Expected: model.AIExpected{Target: target, Generation: 3, IdentityDigest: hashJSON(target.EntryID), InputHash: hashJSON(target), PolicyRevision: 1}, Failure: failure, Sources: []model.AISource{{Ref: "local", Body: []byte("private target content " + string(target.EntryID))}}}
		w.captures[target.EntryID] = capture
		task := Task{Target: target, ID: fmt.Sprintf("task-%d", i), OwnerKey: "original-owner", Capture: &capture, State: "diagnosing", Failure: failure.Cause, CycleID: target.DiagnosticCycle}
		next, err := p.Process(ctx, task)
		require.NoError(t, err)
		diagnosed = append(diagnosed, next)
		if i == 49 {
			require.NoError(t, repo.Close())
			repo, err = OpenRepository(dir)
			require.NoError(t, err)
			p.Repository = repo
		}
	}
	require.Len(t, m.requests, 1, "the same verified technical cause must be diagnosed once even across restart")
	require.Equal(t, 1, readyCalls)
	budget, err := repo.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, budget.Used)
	wire, err := marshalDecisionInput(m.requests[0])
	require.NoError(t, err)
	for _, secret := range []string{"private target content", "file-0", "batch-profile", "batch-mount", "credential-epoch", "job-0"} {
		require.NotContains(t, string(wire), secret)
	}
	require.Contains(t, string(wire), "request_timeout")
	require.Empty(t, w.requests, "planning may not dispatch a worker action")
	for _, task := range diagnosed {
		require.Equal(t, 1, w.reads[task.Target.EntryID], "each object is independently recaptured")
		require.NotNil(t, task.Recovery)
		require.Equal(t, task.Target, task.Recovery.Expected.Target)
		require.Equal(t, task.Target.EntryID, task.Recovery.Action.Arguments.EntryID)
		require.Equal(t, "observe_pending_operation", task.Recovery.Action.DescriptorID)
		require.True(t, strings.HasPrefix(task.Summary, "操作超时"))
		inProgress, err := p.Process(ctx, task)
		require.NoError(t, err)
		require.Equal(t, "verifying_recovery", inProgress.State)
		verified, err := p.Process(ctx, inProgress)
		require.NoError(t, err)
		require.NotNil(t, verified.CompletedRecovery)
	}
	require.Len(t, w.requests, 100, "an independent worker receipt is required for each object")
	require.Zero(t, w.applies)
	conflict := diagnosed[0]
	conflict.State, conflict.Failure, conflict.Recovery, conflict.Response = "diagnosing", "conflict", nil, nil
	conflict.Target.ConflictID = "independent-conflict"
	content := *conflict.Capture
	content.Expected.Target = conflict.Target
	conflict.Capture, w.captures[conflict.Target.EntryID] = &content, content
	_, err = p.Process(ctx, conflict)
	require.NoError(t, err)
	require.Len(t, m.requests, 2, "a content conflict must receive its own diagnosis")
	require.Nil(t, m.requests[1].technicalCause)
	require.Equal(t, content.Sources, m.requests[1].Capture.Sources)
}

func TestTechnicalCauseKeyRequiresSameVerifiedTechnicalScope(t *testing.T) {
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	target := model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: "file"}
	capture := model.AICapture{Kind: model.KindFile, RecoveryDomain: "binary", Expected: model.AIExpected{Target: target, Generation: 7, IdentityDigest: "proof", InputHash: "input", PolicyRevision: settings.PolicyRevision},
		Failure: model.OnlineFailure{SchemaVersion: 1, Operation: "upload", Phase: "dispatch", Cause: "rate_limited", APICode: "99991400", Outcome: "not_dispatched"}}
	task := Task{State: "diagnosing", Target: target, Capture: &capture, Failure: capture.Failure.Cause}
	const credential = "verified-credential"
	makeKey := func(task Task, s config.AISettings, scope FailureScope, epoch string, advertised []ActionDescriptor) string {
		key, _ := technicalCauseKey(task, s, scope, epoch, advertised, AdmissibleRecoveryDescriptors(*task.Capture, advertised))
		return key
	}
	advertised := RecoveryDescriptors(true)
	key := makeKey(task, settings, scope, credential, advertised)
	require.NotEmpty(t, key)
	other := task
	otherCapture := capture
	otherCapture.Expected.InputHash = "different-body-hash"
	otherCapture.Expected.Target.EntryID = "other-file"
	other.Target.EntryID = "other-file"
	other.Capture = &otherCapture
	require.Equal(t, key, makeKey(other, settings, scope, credential, advertised))
	for _, tc := range []struct {
		name string
		edit func(*Task, *config.AISettings, *FailureScope, *string, []ActionDescriptor)
	}{
		{"account identity", func(_ *Task, _ *config.AISettings, scope *FailureScope, _ *string, _ []ActionDescriptor) {
			scope.IdentityHash = "other-account"
		}},
		{"account profile", func(task *Task, _ *config.AISettings, scope *FailureScope, _ *string, _ []ActionDescriptor) {
			scope.ProfileID = "other-profile"
			task.Target.ProfileID, task.Capture.Expected.Target.ProfileID = scope.ProfileID, scope.ProfileID
		}},
		{"configuration", func(_ *Task, _ *config.AISettings, scope *FailureScope, _ *string, _ []ActionDescriptor) {
			scope.ConfigID = "other-config"
		}},
		{"credential epoch", func(_ *Task, _ *config.AISettings, _ *FailureScope, epoch *string, _ []ActionDescriptor) {
			*epoch = "changed"
		}},
		{"policy revision", func(task *Task, s *config.AISettings, _ *FailureScope, _ *string, _ []ActionDescriptor) {
			s.PolicyRevision++
			task.Capture.Expected.PolicyRevision++
		}},
		{"API code", func(task *Task, _ *config.AISettings, _ *FailureScope, _ *string, _ []ActionDescriptor) {
			task.Capture.Failure.APICode = "429"
		}},
		{"dispatch outcome", func(task *Task, _ *config.AISettings, _ *FailureScope, _ *string, _ []ActionDescriptor) {
			task.Capture.Failure.Outcome = "dispatched_unconfirmed"
		}},
		{"capability version", func(_ *Task, _ *config.AISettings, _ *FailureScope, _ *string, actions []ActionDescriptor) {
			actions[0].Version++
		}},
		{"operation phase", func(task *Task, _ *config.AISettings, _ *FailureScope, _ *string, _ []ActionDescriptor) {
			task.Capture.Failure.Phase = "confirm"
		}},
		{"Responses configuration", func(_ *Task, s *config.AISettings, _ *FailureScope, _ *string, _ []ActionDescriptor) {
			s.Model = "other-model"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copyTask, copySettings, copyScope, copyEpoch, copyActions := task, settings, scope, credential, RecoveryDescriptors(true)
			copyCapture := capture
			copyTask.Capture = &copyCapture
			tc.edit(&copyTask, &copySettings, &copyScope, &copyEpoch, copyActions)
			changed := makeKey(copyTask, copySettings, copyScope, copyEpoch, copyActions)
			require.NotEmpty(t, changed)
			require.NotEqual(t, key, changed)
		})
	}
	task.Failure = "conflict"
	require.Empty(t, makeKey(task, settings, scope, credential, advertised))
	task.Failure = capture.Failure.Cause
	require.Empty(t, makeKey(task, settings, scope, CredentialEpochUnobserved, advertised))
	task.Target.ProfileID = "wrong-profile"
	require.Empty(t, makeKey(task, settings, scope, credential, advertised))
}

func TestTechnicalCauseClaimSurvivesRestartWithoutRechargingUnknownDispatch(t *testing.T) {
	ctx := context.Background()
	dir := pipelineDir(t)
	repo, err := OpenRepository(dir)
	require.NoError(t, err)
	limits := config.DefaultAISettings().Budgets
	now := time.Now()
	const key = "stable-technical-facts"
	type reservation struct {
		record   technicalDiagnosis
		reserved bool
		err      error
	}
	results := make(chan reservation, 8)
	for i := range cap(results) {
		go func() {
			record, reserved, err := repo.reserveTechnicalDiagnosis(ctx, key, fmt.Sprintf("cycle-%d", i), limits, now)
			results <- reservation{record, reserved, err}
		}()
	}
	var winners int
	var records []technicalDiagnosis
	for range cap(results) {
		r := <-results
		require.NoError(t, r.err)
		records = append(records, r.record)
		if r.reserved {
			winners++
		}
	}
	require.Equal(t, 1, winners)
	for _, record := range records {
		require.Equal(t, records[0], record)
	}
	require.NoError(t, repo.Close())
	repo, err = OpenRepository(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	reopened, reserved, err := repo.reserveTechnicalDiagnosis(ctx, key, "new-cycle", limits, now.Add(2*time.Minute))
	require.NoError(t, err)
	require.False(t, reserved)
	require.Equal(t, records[0], reopened)
	require.False(t, reopened.Finished)
	diagnoseOnly := config.DefaultAISettings()
	diagnoseOnly.Mode = "diagnose"
	withoutReceipt := useTechnicalDiagnosis(Task{}, diagnoseOnly, technicalCauseEvidence{}, reopened.Advice, "", now.Add(2*time.Minute))
	require.Equal(t, "stopped", withoutReceipt.State)
	require.Equal(t, "shared_diagnosis_unavailable", withoutReceipt.LastError)
	require.Nil(t, withoutReceipt.Recovery)
	usage, err := repo.BudgetUsage(ctx, limits.DailyCalls, now)
	require.NoError(t, err)
	require.EqualValues(t, 1, usage.Used)
	require.EqualValues(t, 1, usage.UnknownUsageCalls)
	require.NoError(t, repo.update(ctx, func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("attempts")).Delete([]byte(reopened.AttemptID))
	}))
	_, reserved, err = repo.reserveTechnicalDiagnosis(ctx, key, "new-cycle", limits, now)
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
	require.False(t, reserved, "a missing original attempt is never permission to start a new one")
}
