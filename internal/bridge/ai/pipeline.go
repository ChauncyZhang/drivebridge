package ai

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

// WorkerPort is implemented by authenticated IPC, never by opening a live DB.
type WorkerPort interface {
	CaptureAI(context.Context, model.AITarget) (model.AICapture, error)
	ValidateAI(context.Context, model.AIPlanRequest) (model.AIValidation, error)
	ApplyAI(context.Context, model.AIApplyRequest) (model.AIApplyReceipt, error)
	CompletedAI(context.Context, model.MountID, string) (model.AICompletedRepair, error)
}
type LearningPort interface {
	LearnAIResult(context.Context, model.MountID, model.AILearningEvidence) ([]model.AIRuleRecord, error)
}

type RecoveryProgressPort interface {
	AIRecoveryProgress(context.Context, model.AIExpected) (model.AIRecoveryProgress, error)
}

type ReadRecoveryObservationPort interface {
	RecheckAIReadRecovery(context.Context, model.AIRecoveryRequest) (model.AIReadRecoveryObservation, error)
}

type RecoveryPort interface {
	AIRecoveryActions(context.Context, model.MountID) ([]ActionDescriptor, error)
	RecoverAI(context.Context, model.AIRecoveryRequest) (model.AIActionResult, error)
	CompletedRecoveryAI(context.Context, model.MountID, string) (model.AICompletedRecovery, error)
}

type DecisionModel interface {
	Decide(context.Context, DecisionRequest) (model.AIResponse, Usage, error)
}
type Pipeline struct {
	CredentialEpoch      string
	TechnicalScope       FailureScope
	VerifyTechnicalScope func(context.Context) bool
	Repository           *Repository
	Worker               WorkerPort
	Model                DecisionModel
	Settings             func(context.Context) (config.AISettings, error)
	Ready                func(context.Context, config.AISettings, string) error
	SharedCooldown       func(context.Context, Task, config.AISettings, time.Time) (time.Time, error)
	// BeforeDispatch uses the retained repository's durable first-send guard.
	BeforeDispatch       func(context.Context, Task) (Task, error)
	RetireAbsentApply    func(context.Context, model.AIApplyRequest) error
	RetireAbsentRecovery func(context.Context, model.AIRecoveryRequest) error
}

func (p *Pipeline) technicalScopeCurrent(ctx context.Context) bool {
	return p.VerifyTechnicalScope != nil && p.VerifyTechnicalScope(ctx)
}

// Each invocation advances one persisted phase. In particular Apply and action
// identifiers are saved by Runner before a mutation can be sent.
func (p *Pipeline) Process(ctx context.Context, t Task) (Task, error) {
	probe := false
	if p.Repository != nil {
		var err error
		probe, err = p.Repository.IsConnectionProbe(ctx, t)
		if err != nil {
			return t, err
		}
	}
	t.connectionProbe = probe
	if t.TargetBinding != "" && (p.Repository == nil || p.Repository.protection == nil || t.targetBinding == nil || t.targetBinding.taskID != t.ID || t.targetBinding.cycleID != t.CycleID || t.targetBinding.artifact != t.TargetBinding || t.targetBinding.RepositorySource != p.Repository.protection.source) {
		return t, ErrEvidenceIntegrity
	}
	if t.TargetBinding != "" {
		evidence, err := p.Repository.Evidence(ctx, t.ID)
		if err != nil {
			return t, err
		}
		if hashJSON(evidence.Current) != hashJSON(t) {
			return t, ErrTaskChanged
		}
	}
	s, err := p.Settings(ctx)
	if err != nil {
		return t, err
	}
	allowed := probe
	for _, id := range s.AllowedMounts {
		allowed = allowed || id == t.Target.MountID
	}
	if next, handled := normalizePolicyIntent(t, s, allowed); handled {
		return next, nil
	}
	if (s.Mode == "off" || !allowed) && !passiveReceipt(t) {
		t.State = "canceled"
		return t, nil
	}
	if t.Capture != nil && t.Capture.Expected.PolicyRevision != s.PolicyRevision && !passiveReceipt(t) && t.State != "learning" {
		t.Replans++
		t.State = "queued"
		t.Capture = nil
		t.Response = nil
		t.Apply = nil
		t.Recovery = nil
		t.LastError = "policy_changed_recapture"
		return t, nil
	}
	t.NextAt = time.Time{}
	if t.Failure == "probe" {
		if t.CancellationRequested || terminal(t.State) {
			return t, nil
		}
		if p.Ready == nil {
			return p.modelError(t, &Error{Code: "probe_unavailable"}, s)
		}
		if er := p.Ready(ctx, s, t.CycleID); er != nil {
			return p.modelError(t, er, s)
		}
		t.State = "completed"
		t.Summary = "Responses 协议和自动处理能力检查通过"
		t.LastError = ""
		return t, nil
	}
	if p.SharedCooldown != nil && t.OwnerKey != "" && !t.CancellationRequested && !passiveReceipt(t) {
		switch t.State {
		case "queued", "diagnosing", "recovering":
			now := time.Now()
			until, err := p.SharedCooldown(ctx, t, s, now)
			if err != nil {
				return t, err
			}
			if now.Before(until) {
				t.LastError = "shared_server_cooldown"
				return waitTask(t, WaitService, ResumeCondition{Event: SharedCooldownEvent, NotBefore: until}, now), nil
			}
		}
	}
	switch t.State {
	case "waiting_worker":
		if passiveReceipt(t) {
			t.State = t.ResumeState
			if t.State == "executing" {
				t.State = "verifying"
			}
			if t.State == "executing_recovery" {
				t.State = "verifying_recovery"
			}
			t.ResumeState = ""
			return t, nil
		}
		if _, er := p.Worker.CaptureAI(ctx, t.ActionTarget()); er != nil {
			t.NextAt = time.Now().Add(30 * time.Second)
			return t, nil
		}
		t.State = t.ResumeState
		if t.State == "" {
			t.State = "queued"
		}
		t.ResumeState = ""
		t.Failures = 0
	case "queued":
		capture, er := p.Worker.CaptureAI(ctx, t.ActionTarget())
		if er != nil {
			return p.workerError(t, er)
		}
		t.Capture = &capture
		if t.OwnerKey == "" && t.TargetBinding == "" {
			t.CycleID = hashJSON([]any{capture.Expected.Target.MountID, capture.Expected.Target.EntryID, capture.Expected.Target.DiagnosticCycle})
		} else if t.CycleID == "" {
			return t, ErrFailurePage
		}
		if waiting, yes := waitOnUnprovenCreation(t, time.Now()); yes {
			return waiting, nil
		}
		t.State = "diagnosing"
		if t.Target.EntryID != "" {
			if er = p.Repository.reserveTaskEntryCycle(ctx, t, time.Now()); er != nil {
				return p.modelError(t, er, s)
			}
		}
		if waiting, yes := waitOnCooldown(t, time.Now()); yes {
			return waiting, nil
		}
		if s.Mode == "auto" && s.UseLearnedRules && t.Failure == "unsupported_content" {
			if response := replayLearnedCreateFormat(capture); response != nil {
				t.State, t.Response, t.LastError = "validating", response, ""
				return t, nil
			}
		}
		if s.Mode == "auto" && s.UseLearnedRules && len(capture.Recipes) == 1 {
			t.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: capture.Recipes[0]}
			if len(capture.RecipeIDs) > 0 {
				t.Recovery.RecipeID = capture.RecipeIDs[0]
			}
			t.Recovery.ActionHash = RecoveryHash(*t.Recovery)
			t.State = "executing_recovery"
		}
		t.LastError = ""
	case "diagnosing", "planning", "recovering":
		if evaluationTask(t) {
			ctx = context.WithValue(ctx, evaluationChargeKey{}, evaluationChargeTask{ID: t.ID, Revision: t.Revision})
		}
		fresh, er := p.Worker.CaptureAI(ctx, t.ActionTarget())
		if er != nil {
			return p.workerError(t, er)
		}
		if t.Capture == nil || fresh.Expected != t.Capture.Expected {
			return p.workerError(t, model.ErrVersionChanged)
		}
		t.Capture = &fresh
		if waiting, yes := waitOnUnprovenCreation(t, time.Now()); yes {
			return waiting, nil
		}
		if waiting, yes := waitOnCooldown(t, time.Now()); yes {
			return waiting, nil
		}
		kind := "diagnose"
		var actions []ActionDescriptor
		var causeKey string
		var causeFacts technicalCauseEvidence
		if t.State == "diagnosing" || t.State == "recovering" {
			port, ok := p.Worker.(RecoveryPort)
			if !ok && t.State == "recovering" {
				t.State = "stopped"
				t.LastError = "recovery_unavailable"
				return t, nil
			}
			if ok {
				advertised, capabilityErr := port.AIRecoveryActions(ctx, t.Target.MountID)
				if capabilityErr != nil && t.State == "recovering" {
					return p.workerError(t, capabilityErr)
				}
				if capabilityErr == nil {
					actions = AdmissibleRecoveryDescriptors(*t.Capture, advertised)
					causeKey, causeFacts = technicalCauseKey(t, s, p.TechnicalScope, p.CredentialEpoch, advertised, actions)
				}
			}
			// Missing recovery capability is explicit evidence for diagnosis,
			// but does not block an independently validated content conversion.
		}
		if t.State == "recovering" {
			kind = "recover"
			if len(actions) == 0 {
				t.State = "stopped"
				t.LastError = "no_implemented_recovery_action"
				return t, nil
			}
		}
		if t.State == "planning" {
			kind = "merge"
			if t.Failure == "unsupported_content" || t.Failure == "ai_rule_quarantined" {
				kind = "convert"
			}
		}
		if causeKey == "" && p.Ready != nil {
			if er := p.Ready(ctx, s, t.CycleID); er != nil {
				return p.modelError(t, er, s)
			}
		}
		current, policyErr := p.Settings(ctx)
		if policyErr != nil {
			return t, policyErr
		}
		if !sameDecisionSettings(current, s, t.Target.MountID) {
			return p.workerError(t, model.ErrVersionChanged)
		}
		if causeKey != "" {
			if !p.technicalScopeCurrent(ctx) {
				return p.workerError(t, model.ErrVersionChanged)
			}
			return p.diagnoseTechnicalCause(ctx, t, s, causeKey, causeFacts)
		}
		id, er := p.Repository.ReserveCall(ctx, t.CycleID, kind, s.Budgets, time.Now())
		if er != nil {
			return p.modelError(t, er, s)
		}
		callCtx, stop, contextErr := p.Repository.CallContext(ctx, id)
		if contextErr != nil {
			return p.modelError(t, contextErr, s)
		}
		response, usage, er := p.Model.Decide(callCtx, DecisionRequest{ValidationFeedback: t.ValidationFeedback, Kind: kind, Capture: *t.Capture, Previous: t.Previous, AllowedActions: actions, Objective: "Resolve this sync failure autonomously. Use full-source patches for short targets or exact unique before_text anchors for long targets, following the system protocol. Use supplied SHA256 values. Preserve protected markers exactly. Previous validation feedback: " + t.LastError})
		stop()
		finishErr := p.Repository.FinishCall(context.WithoutCancel(ctx), id, usage, time.Now())
		if finishErr != nil {
			return t, finishErr
		}
		if er != nil {
			return p.modelError(t, er, s)
		}
		t.Summary = response.Summary
		t.Response = &response
		t.ValidationFeedback = nil
		t.LastError = ""
		if (kind != "diagnose" || s.Mode != "diagnose") && needsConditionRecheck(kind, response, actions) {
			t.LastError = "external_condition"
			if t.OwnerKey == "" {
				t.State = "stopped"
				return t, nil
			}
			t = waitForObservation(t, externalWaitReason(t.Capture.Failure.Cause), time.Now())
			if t.Wait.Reason == WaitCredentials || t.Wait.Reason == WaitPermission {
				t.Wait.Condition.CredentialEpoch = p.CredentialEpoch
			}
			return t, nil
		}
		if response.Assessment == "unsupported" && kind != "diagnose" {
			t.State, t.LastError = "stopped", "external_condition"
			return t, nil
		}
		if kind == "diagnose" {
			if s.Mode == "diagnose" {
				t.State = "completed"
				return t, nil
			}
			if response.StopReason != nil || response.Assessment == "wait_external" || response.Assessment == "unsupported" {
				t.State = "stopped"
				t.LastError = "external_condition"
				return t, nil
			}
			if t.Capture.Failure.Outcome == "dispatched_unconfirmed" || !t.Capture.RemoteFresh && !t.Capture.PreCreate || t.Failure != "conflict" && t.Failure != "unsupported_content" && t.Failure != "ai_rule_quarantined" {
				t.State = "recovering"
			} else {
				t.State = "planning"
			}
		} else if kind == "recover" {
			if len(response.Actions) != 1 || response.StopReason != nil {
				t.State = "stopped"
				t.LastError = "recovery_evidence_required"
				return t, nil
			}
			advertised := false
			for _, descriptor := range actions {
				advertised = advertised || descriptor.ID == response.Actions[0].DescriptorID && descriptor.Version == response.Actions[0].DescriptorVersion
			}
			if !advertised {
				t.State = "stopped"
				t.LastError = "unadvertised_recovery_action"
				return t, nil
			}
			t.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: t.Capture.Expected, FailureCause: t.Capture.Failure.Cause, Action: response.Actions[0]}
			t.Recovery.ActionHash = RecoveryHash(*t.Recovery)
			t.State = "executing_recovery"
		} else {
			if response.StopReason != nil {
				t.State = "stopped"
				t.LastError = "evidence_insufficient"
			} else {
				t.State = "validating"
			}
		}
	case "validating":
		if er := p.Repository.ReservePlan(ctx, t.CycleID, repairPlanHash(t.Capture.Expected.InputHash, t.Response.Patches)); er != nil {
			return p.modelError(t, er, s)
		}
		validation, er := p.Worker.ValidateAI(ctx, model.AIPlanRequest{Expected: t.Capture.Expected, Response: *t.Response, RequestID: t.ID})
		if er != nil {
			return p.workerError(t, er)
		}
		if !validation.Valid {
			t.State = "stopped"
			t.LastError = "validation_rejected"
			return t, nil
		}
		t.Losses = append([]string(nil), validation.Losses...)
		t.Apply = &model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected}
		if s.Mode == "review" {
			t.State = "awaiting_review"
			t.NextAt = time.Now().Add(24 * time.Hour)
		} else {
			t.State = "executing"
		}
	case "executing":
		if t.Apply == nil {
			return t, ErrNotFound
		}
		if p.BeforeDispatch != nil {
			var err error
			t, err = p.BeforeDispatch(ctx, t)
			if err != nil {
				return t, err
			}
		}
		receipt, er := p.Worker.ApplyAI(ctx, *t.Apply)
		if er != nil {
			if p.BeforeDispatch != nil {
				return awaitRetainedReceipt(t), nil
			}
			return p.workerError(t, er)
		}
		t.Receipt = &receipt
		t.State = "verifying"
	case "verifying":
		completed, er := p.Worker.CompletedAI(ctx, t.Target.MountID, t.Apply.RequestID)
		if er != nil {
			if t.CancellationRequested && errors.Is(er, model.ErrAIReceiptAbsent) {
				t.State = "canceled"
				return t, nil
			}
			if errors.Is(er, model.ErrAIReceiptAbsent) && s.Mode == "auto" && allowed && !t.CancellationRequested &&
				(p.BeforeDispatch == nil || p.RetireAbsentApply != nil) {
				if next, handled, absentErr := p.recheckAbsentApply(ctx, t, s); handled || absentErr != nil {
					return next, absentErr
				}
			}
			if p.BeforeDispatch != nil {
				return awaitRetainedReceipt(t), nil
			}
			if errors.Is(er, model.ErrAIJobBlocked) {
				if _, supported := p.Worker.(ApplyReceiptPort); supported && (s.Mode != "auto" || !allowed || t.CancellationRequested) {
					if t.CancellationRequested {
						t.State, t.LastError = "canceled", ""
						return t, nil
					}
					t.LastError = "accepted_repair_waiting_auto"
					return waitForObservation(t, WaitObservation, time.Now()), nil
				}
				if s.Mode == "auto" && allowed && !t.CancellationRequested {
					if next, handled, handoffErr := p.recheckAcceptedApply(ctx, t, s); handled || handoffErr != nil {
						return next, handoffErr
					}
				}
				t.State = "stopped"
				t.LastError = "accepted_job_blocked"
				return t, nil
			}
			if errors.Is(er, model.ErrVersionChanged) {
				t.State = "stale"
				t.LastError = "superseded_by_newer_plan"
				return t, nil
			}
			t.NextAt = time.Now().Add(10 * time.Second)
			t.LastError = "awaiting_readback"
			return t, nil
		}
		if completed.FinalSnapshot == "" || p.BeforeDispatch != nil && (!applyReceiptMatches(*t.Apply, completed.Receipt) ||
			completed.InputHash != t.Apply.Expected.InputHash || completed.OutputHash != t.Apply.CandidateHash || !repositoryHash(completed.ValidationHash)) {
			t.NextAt = time.Now().Add(10 * time.Second)
			return t, nil
		}
		t.Completed = &completed
		if t.Receipt == nil {
			t.Receipt = &completed.Receipt
		}
		if p.BeforeDispatch != nil && t.CancellationRequested {
			t.State, t.LastError = "canceled", ""
			return t, nil
		}
		t.State = "learning"
		t.LastError = ""
	case "executing_recovery":
		if t.Recovery != nil {
			if er := p.Repository.ReservePlan(ctx, t.CycleID, hashJSON([]any{"recovery", t.Recovery.Expected.InputHash, t.Recovery.Action.DescriptorID, t.Recovery.Action.Arguments})); er != nil {
				return p.modelError(t, er, s)
			}
		}
		port, ok := p.Worker.(RecoveryPort)
		if !ok || t.Recovery == nil {
			t.State = "stopped"
			return t, nil
		}
		if p.BeforeDispatch != nil {
			var err error
			t, err = p.BeforeDispatch(ctx, t)
			if err != nil {
				return t, err
			}
		}
		result, er := port.RecoverAI(ctx, *t.Recovery)
		if er != nil {
			if p.BeforeDispatch != nil {
				return awaitRetainedReceipt(t), nil
			}
			return p.workerError(t, er)
		}
		if result.Outcome == "cooldown" {
			t.NextAt = result.RetryAt
			return t, nil
		}
		t.State = "verifying_recovery"
		t.VerifyUntil = time.Now().Add(5 * time.Minute)
	case "verifying_recovery":
		port, ok := p.Worker.(RecoveryPort)
		if !ok || t.Recovery == nil {
			t.State = "stopped"
			return t, nil
		}
		proof, er := port.CompletedRecoveryAI(ctx, t.Target.MountID, t.Recovery.ActionID)
		mismatched := er == nil && !RecoveryReceiptMatches(*t.Recovery, proof)
		if mismatched {
			er = model.ErrUnknownResult
		}
		if er != nil && p.BeforeDispatch != nil && !(t.CancellationRequested && errors.Is(er, model.ErrAIReceiptAbsent)) {
			if errors.Is(er, model.ErrAIReceiptAbsent) && s.Mode == "auto" && allowed && p.RetireAbsentRecovery != nil {
				if next, handled, err := p.recheckRetainedUnacceptedRecovery(ctx, t, s, port); handled || err != nil {
					return next, err
				}
			}
			return awaitRetainedReceipt(t), nil
		}
		if errors.Is(er, model.ErrAIReceiptAbsent) {
			if t.CancellationRequested {
				t.State = "canceled"
				return t, nil
			}
			if s.Mode == "auto" && allowed {
				if next, handled, policyErr := p.recheckPolicyRecovery(ctx, t, s); handled || policyErr != nil {
					return next, policyErr
				}
			}
			if s.Mode == "auto" && allowed && readonlyRefreshIntent(t) {
				if next, handled, absentErr := p.recheckAbsentRead(ctx, t, s); handled || absentErr != nil {
					return next, absentErr
				}
			}
			if s.Mode == "auto" && allowed && t.Recovery.Expected.PolicyRevision == s.PolicyRevision && (absentOriginalJobAdmission(t) || originalNamespaceObservationIntent(t)) {
				t.State = "executing_recovery"
				t.LastError = "original_recovery_not_admitted"
				return t, nil
			}
		}
		if er != nil {
			if s.Mode == "auto" && allowed && !t.CancellationRequested && (errors.Is(er, model.ErrUnknownResult) || errors.Is(er, model.ErrVersionChanged)) {
				if next, handled, policyErr := p.recheckPolicyRecovery(ctx, t, s); handled || policyErr != nil {
					return next, policyErr
				}
				if next, handled, recheckErr := p.recheckReadRecovery(ctx, t, s); handled || recheckErr != nil {
					return next, recheckErr
				}
			}
			if !t.VerifyUntil.IsZero() && time.Now().Before(t.VerifyUntil) {
				t.NextAt = time.Now().Add(10 * time.Second)
				t.LastError = "awaiting_recovery_readback"
				if mismatched {
					t.LastError = "recovery_receipt_mismatch"
				}
				return t, nil
			}
			t.LastError = "recovery_unconfirmed"
			if t.OwnerKey != "" {
				if mismatched {
					t.LastError = "recovery_receipt_mismatch"
				}
				return waitForObservation(t, WaitObservation, time.Now()), nil
			}
			t.State = "stopped"
			return t, nil
		}
		t.CompletedRecovery = &proof
		if p.BeforeDispatch != nil && t.CancellationRequested {
			t.State, t.LastError = "canceled", ""
			return t, nil
		}
		if originalNamespaceObservationIntent(t) {
			t.State, t.LastError = "completed", ""
			if t.CancellationRequested {
				t.State = "canceled"
			}
			return t, nil
		}
		if acceptedApplyContinuation(t) && (proof.DescriptorID == "retry_not_dispatched" || proof.DescriptorID == "replan_latest" || proof.DescriptorID == "resume_dependency") {
			return p.finishApplyContinuation(ctx, t, proof)
		}
		if t.CancellationRequested || s.Mode != "auto" || !allowed {
			if t.OriginalFailure != nil && (proof.DescriptorID == "refresh_document" || proof.DescriptorID == "refresh_metadata" || proof.DescriptorID == "observe_pending_operation") {
				if t.CancellationRequested {
					t.State, t.LastError = "canceled", ""
					t.Summary = "自动处理已取消，已保留恢复动作的核验记录"
					return t, nil
				}
				t.LastError = "recovery_verified_waiting_auto"
				t.Summary = "恢复动作已核验，原同步任务仍待继续"
				return waitForObservation(t, WaitObservation, time.Now()), nil
			}
			t.State = "completed"
			t.LastError = ""
			t.Summary = "已提交的恢复动作已完成核验"
			return t, nil
		}
		progressPort, ok := p.Worker.(RecoveryProgressPort)
		if !ok {
			t.LastError = "original_recovery_progress_unavailable"
			return waitForObservation(t, WaitWorker, time.Now()), nil
		}
		progress, er := progressPort.AIRecoveryProgress(ctx, proof.Expected)
		if er != nil {
			return p.workerError(t, er)
		}
		if time.Now().Before(progress.RetryAt) {
			t.NextAt, t.LastError = progress.RetryAt, "original_recovery_cooldown"
			return t, nil
		}
		if progress.Stale {
			t.State = "stale"
			t.LastError = "input_changed"
			return t, nil
		}
		if !progress.Done {
			if p.BeforeDispatch != nil {
				if !currentReadProgress(t, progress, s, false) || !retainedProgressPermits(progress, progress.NextAction) ||
					progress.NextAction == t.Recovery.Action.DescriptorID && CaptureEpoch(*progress.Capture) == CaptureEpoch(*t.Capture) {
					t.LastError, t.NextAt = "retained_progress_unverified", time.Now().Add(10*time.Second)
					return t, nil
				}
				t.retainedProgress = &progress
			}
			if s.LearnRules {
				p.learnEvidence(ctx, &t, model.AILearningEvidence{Kind: "recovery", Recovery: &proof})
			}
			t.RecoveryHistory = append(t.RecoveryHistory, proof)
			t.Previous = append(t.Previous, model.AIActionResult{ActionID: proof.ActionID, Outcome: "completed", EvidenceRefs: []string{proof.VerificationHash}})
			t.CompletedRecovery = nil
			return p.advanceOriginalRecovery(t, progress)
		}
		if acceptedApplyContinuation(t) {
			return p.finishApplyContinuation(ctx, t, proof)
		}
		t.State, t.LastError = "completed", ""
		if s.LearnRules && proof.Expected.PolicyRevision == s.PolicyRevision {
			t.State = "learning"
		}
	case "learning":
		if t.Recovery != nil && (t.CompletedRecovery == nil || !RecoveryReceiptMatches(*t.Recovery, *t.CompletedRecovery)) {
			t.CompletedRecovery = nil
			t.State, t.LastError = "verifying_recovery", "recovery_receipt_mismatch"
			return t, nil
		}
		t.State, t.LastError = "completed", ""
		if s.LearnRules && s.Mode == "auto" && allowed && !t.CancellationRequested {
			if t.CompletedRecovery == nil {
				p.learnEvidence(ctx, &t, model.AILearningEvidence{Kind: "repair", Repair: t.Completed})
			} else if t.CompletedRecovery.Expected.PolicyRevision == s.PolicyRevision {
				p.learnEvidence(ctx, &t, model.AILearningEvidence{Kind: "recovery", Recovery: t.CompletedRecovery})
			}
		}

	case "awaiting_review":
		t.NextAt = time.Now().Add(24 * time.Hour)
	default:
		t.State = "stopped"
		t.LastError = "invalid_phase"
	}
	return t, nil
}

func awaitRetainedReceipt(t Task) Task {
	t.LastError = "awaiting_readback"
	t.NextAt = time.Now().Add(10 * time.Second)
	return t
}

func needsConditionRecheck(kind string, response model.AIResponse, actions []ActionDescriptor) bool {
	if response.Assessment == "wait_external" {
		return true
	}
	if response.Assessment != "needs_observation" {
		return false
	}
	if kind == "recover" && len(response.Actions) == 1 && response.StopReason == nil {
		requested := response.Actions[0]
		for _, implemented := range actions {
			if implemented.ID == requested.DescriptorID && implemented.Version == requested.DescriptorVersion && implemented.ReadOnly {
				return false
			}
		}
	}
	return true
}
func (p *Pipeline) workerError(t Task, err error) (Task, error) {
	var detailed interface {
		AIValidationFeedback() *model.AIValidationFeedback
	}
	if errors.As(err, &detailed) {
		t.ValidationFeedback = detailed.AIValidationFeedback()
	}
	t.Failures++
	if errors.Is(err, model.ErrAIFormatNeedsMerge) && t.State == "validating" && t.ProposalRetries < 2 {
		t.ProposalRetries++
		t.Failure = "conflict"
		t.State = "planning"
		t.Response = nil
		t.LastError = "merge concurrent source changes and adapt only unsupported presentation"
		return t, nil
	}
	if errors.Is(err, model.ErrAIRepeatedAction) {
		t.State = "stopped"
		t.LastError = "recovery_no_new_evidence"
		return t, nil
	}
	if errors.Is(err, model.ErrVersionChanged) && t.State != "queued" && t.Receipt == nil {
		t.Replans++
		t.State = "queued"
		t.Capture = nil
		t.Response = nil
		t.Apply = nil
		t.Recovery = nil
		t.NextAt = time.Now().Add(10 * time.Second)
		if t.Replans > 2 {
			t.NextAt = time.Now().Add(30 * time.Second)
		}
		t.LastError = "input_changed_recapturing"
		return t, nil
	}
	if t.State == "validating" && (errors.Is(err, ErrInvalidProposal) || errors.Is(err, model.ErrUnsupportedContent)) && t.ProposalRetries < 2 {
		t.ProposalRetries++
		t.State = "planning"
		t.Response = nil
		t.LastError = "candidate_failed_source_format_or_capability_checks_rebuild_minimally"
		return t, nil
	}
	if errors.Is(err, model.ErrVersionChanged) {
		t.State = "stale"
		t.LastError = "input_changed"
		return t, nil
	}
	if errors.Is(err, model.ErrUnsupportedContent) || errors.Is(err, ErrInvalidProposal) {
		t.State = "stopped"
		t.LastError = "validation_or_worker_rejected"
		return t, nil
	}
	t.LastError = "worker_unavailable"
	if t.OwnerKey != "" {
		return waitForObservation(t, WaitWorker, time.Now()), nil
	}
	t.ResumeState = t.State
	if t.Recovery != nil {
		t.ResumeState = "verifying_recovery"
	} else if t.Apply != nil {
		t.ResumeState = "verifying"
	}
	t.State = "waiting_worker"
	t.NextAt = time.Now().Add(10 * time.Second)
	return t, nil
}
func (p *Pipeline) modelError(t Task, err error, settings ...config.AISettings) (Task, error) {
	if errors.Is(err, errEvaluationModelPriority) {
		t.ResumeState, t.State = t.State, "waiting_slot"
		return t, nil
	}
	if evaluationTask(t) && errors.Is(err, ErrTaskChanged) {
		return t, err
	}
	var output *Error
	if errors.As(err, &output) && output.Feedback != nil && (output.Code == "invalid_output" || output.Code == "incomplete_response") {
		t.ValidationFeedback = output.Feedback
		t.Response = nil
		t.LastError = output.Code
		t.OutputCorrections++
		if t.OutputCorrections <= 2 && (t.State == "diagnosing" || t.State == "planning" || t.State == "recovering") {
			t.NextAt = time.Now().Add(time.Second)
			return t, nil
		}
		if t.ID != "" && (t.OwnerKey != "" || t.connectionProbe) && len(settings) == 1 {
			return waitTask(t, WaitAIConfiguration, ResumeCondition{Event: "model_configuration_changed", Epoch: ModelConfigurationEpoch(settings[0])}, time.Now()), nil
		}
		t.State = "stopped"
		return t, nil
	}
	var revoked *Error
	if errors.As(err, &revoked) && revoked.Code == "policy_revoked" {
		t.State = "queued"
		t.Capture = nil
		t.Response = nil
		t.Apply = nil
		t.Recovery = nil
		t.LastError = "policy_changed_recapturing"
		t.NextAt = time.Now().Add(time.Second)
		return t, nil
	}
	if errors.Is(err, ErrBudget) {
		var limit *BudgetError
		if errors.As(err, &limit) {
			return waitForBudget(t, limit.BudgetLimit, time.Now()), nil
		}
		t.State, t.LastError = "stopped", "budget_exhausted"
		return t, nil
	}
	t.Failures++
	t.LastError = "ai_unavailable"
	t.NextAt = time.Now().Add(30 * time.Second)
	var api *Error
	if errors.As(err, &api) {
		t.LastError = api.Code
		setup := api.Code == "credential_unavailable" || api.Code == "invalid_configuration" || api.Code == "unsupported_stream" || api.Code == "probe_echo_mismatch" || api.Code == "probe_patch_mismatch" || api.HTTPStatus == 400 || api.HTTPStatus == 401 || api.HTTPStatus == 403 || api.HTTPStatus == 404
		if setup && t.ID != "" && (t.OwnerKey != "" || t.connectionProbe) && len(settings) == 1 {
			return waitTask(t, WaitAIConfiguration, ResumeCondition{Event: "model_configuration_changed", Epoch: ModelConfigurationEpoch(settings[0])}, time.Now()), nil
		}
		if api.RetryAfter > 0 {
			t.NextAt = time.Now().Add(api.RetryAfter)
		}
		retryable := api.Code == "transport_error" || api.Code == "request_timeout" || api.HTTPStatus == 429 || api.HTTPStatus >= 500
		if retryable && t.ID != "" && (t.OwnerKey != "" || t.connectionProbe) && t.CycleID != "" {
			delay := min(30*time.Minute, 30*time.Second*time.Duration(1<<min(t.Failures-1, 6)))
			delay = max(delay, api.RetryAfter)
			return waitTask(t, WaitService, ResumeCondition{Event: "model_retry_after", NotBefore: time.Now().Add(delay)}, time.Now()), nil
		}
		if !retryable || t.Failures >= 2 {
			t.State = "stopped"
		}
	} else {
		t.State = "stopped"
	}

	return t, nil
}

func (p *Pipeline) learnEvidence(ctx context.Context, t *Task, evidence model.AILearningEvidence) {
	port, ok := p.Worker.(LearningPort)
	if !ok {
		return
	}
	records, err := port.LearnAIResult(ctx, t.Target.MountID, evidence)
	if err != nil {
		t.LastError = "learning_not_published"
		return
	}
	t.Rules = append(t.Rules, records...)
	if err = p.Repository.PublishRules(ctx, records); err != nil {
		t.LastError = "learning_registry_unavailable"
	}
}

// Transform identifiers describe a patch; changing an annotation does not buy
// another distinct candidate or consume another plan slot.
func repairPlanHash(input string, patches []model.AIPatch) string {
	canonical := append([]model.AIPatch(nil), patches...)
	for i := range canonical {
		canonical[i].TransformID = ""
	}
	return hashJSON([]any{"repair", input, canonical})
}
