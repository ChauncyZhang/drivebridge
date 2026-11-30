package ai

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const technicalDiagnosesBucket = "technical_diagnoses"

// These are application-classified facts. The model receives no target,
// content, path, account identifier, credential marker or opaque error text.
type technicalCauseEvidence struct {
	Operation    string             `json:"operation"`
	Phase        string             `json:"phase"`
	Cause        string             `json:"cause"`
	APICode      string             `json:"api_code,omitempty"`
	Outcome      string             `json:"dispatch_outcome"`
	Action       string             `json:"diagnostic_action,omitempty"`
	CancelOrigin string             `json:"deadline_origin,omitempty"`
	ReadOnly     []ActionDescriptor `json:"read_only_capabilities"`
}

func technicalCauseKey(t Task, s config.AISettings, scope FailureScope, epoch string, advertised, actions []ActionDescriptor) (string, technicalCauseEvidence) {
	var facts technicalCauseEvidence
	if t.Capture == nil || t.State != "diagnosing" || t.CancellationRequested || t.Apply != nil || t.Recovery != nil ||
		scope.ConfigID == "" || scope.MountID == "" || scope.ProfileID == "" || scope.IdentityHash == "" ||
		epoch == "" || epoch == CredentialEpochUnobserved {
		return "", facts
	}
	c := t.Capture
	target, captured := t.ActionTarget(), c.Expected.Target
	if target.MountID != scope.MountID || captured.MountID != scope.MountID || target.ProfileID != scope.ProfileID || captured.ProfileID != scope.ProfileID ||
		target.Type != captured.Type || target.NamespaceID != captured.NamespaceID || target.RepositoryID != "" || captured.RepositoryID != "" ||
		target.EntryID == "" || target.EntryID != captured.EntryID || target.JobID != "" && target.JobID != captured.JobID ||
		target.ConflictID != "" || captured.ConflictID != "" || c.Expected.IdentityDigest == "" || c.Expected.InputHash == "" ||
		c.DraftEdited || c.Expected.DraftEdited || c.Expected.PolicyRevision != s.PolicyRevision {
		return "", facts
	}
	switch t.Failure {
	case "conflict", "unsupported_content", "ai_rule_quarantined":
		return "", facts
	}
	f := c.Failure
	switch f.Cause {
	case "request_timeout", "service_unavailable", "rate_limited", "connection_error", "network_error", "transport_error", "tls_error", "dns_error",
		"auth_required", "credential_unavailable", "scope_missing":
	default:
		return "", facts
	}
	switch f.Outcome {
	case "not_dispatched", "rejected_verified", "dispatched_unconfirmed", "unknown":
	default:
		return "", facts
	}
	if f.SchemaVersion != 1 || !technicalLabel(f.Operation, false) || !technicalLabel(f.Phase, false) || !technicalLabel(f.Action, true) ||
		f.CancelOrigin != "" && f.CancelOrigin != "phase_deadline" ||
		!technicalAPICode(f.APICode) {
		return "", facts
	}
	facts = technicalCauseEvidence{Operation: f.Operation, Phase: f.Phase, Cause: f.Cause, APICode: f.APICode, Outcome: f.Outcome, Action: f.Action, CancelOrigin: f.CancelOrigin, ReadOnly: []ActionDescriptor{}}
	for _, action := range actions {
		if action.ReadOnly {
			facts.ReadOnly = append(facts.ReadOnly, action)
		}
	}
	// Include the worker's capability set even when this release cannot use an
	// advertised capability. Only the normalized local read subset goes on wire.
	return hashJSON([]any{technicalCausePrompt, scope, epoch, ModelConfigurationEpoch(s), s.Revision, s.PolicyRevision, s.Mode, technicalCapabilities(advertised), facts}), facts
}

func technicalCapabilities(advertised []ActionDescriptor) []string {
	capabilities := make([]string, 0, len(advertised))
	for _, action := range advertised {
		capabilities = append(capabilities, hashJSON([]any{action.ID, action.Version, action.ReadOnly}))
	}
	slices.Sort(capabilities)
	return capabilities
}

func technicalAPICode(code string) bool {
	return len(code) <= 20 && strings.Trim(code, "0123456789") == ""
}

func technicalLabel(s string, optional bool) bool {
	if s == "" {
		return optional
	}
	return len(s) <= 64 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

type technicalAdvice struct {
	Assessment string `json:"assessment"`
	Summary    string `json:"summary"`
}

func sharedTechnicalAdvice(r model.AIResponse) *technicalAdvice {
	if r.Kind != "diagnose" || r.SchemaVersion != "1" || len(r.Evidence) != 0 || len(r.Patches) != 0 || len(r.Decisions) != 0 ||
		len(r.Actions) != 0 || r.Rule != nil || len(r.MissingEvidence) != 0 || r.StopReason != nil {
		return nil
	}
	advice := &technicalAdvice{Assessment: r.Assessment, Summary: r.Summary}
	if !advice.valid() {
		return nil
	}
	return advice
}

func (a technicalAdvice) valid() bool {
	switch a.Assessment {
	case "repairable", "needs_observation", "wait_external", "unsupported":
		return strings.TrimSpace(a.Summary) != "" && len(a.Summary) <= 2000
	default:
		return false
	}
}

type technicalDiagnosis struct {
	AttemptID string           `json:"attempt_id"`
	Deadline  time.Time        `json:"deadline"`
	Finished  bool             `json:"finished"`
	Advice    *technicalAdvice `json:"advice,omitempty"`
}

func readTechnicalDiagnosis(tx *bolt.Tx, key string) (technicalDiagnosis, error) {
	var record technicalDiagnosis
	if err := aiGet(tx, technicalDiagnosesBucket, key, &record); err != nil {
		return record, err
	}
	var a attempt
	if err := aiGet(tx, "attempts", record.AttemptID, &a); err != nil {
		return record, ErrEvidenceIntegrity
	}
	if record.AttemptID == "" || a.ID != record.AttemptID || a.Kind != "diagnose" || a.Started.IsZero() || a.Budget <= 0 ||
		!a.Started.Add(a.Budget).Equal(record.Deadline) || a.Finished != record.Finished ||
		record.Advice != nil && (!record.Finished || !record.Advice.valid()) {
		return record, ErrEvidenceIntegrity
	}
	return record, nil
}

// Reserve the existing cycle's budget and claim the shared diagnostic in one
// write. A crash leaves a claim and its original charge, never a second call.
func (r *Repository) reserveTechnicalDiagnosis(ctx context.Context, key, cycle string, limits config.AIBudgets, now time.Time) (record technicalDiagnosis, reserved bool, err error) {
	if cycle == "" {
		return record, false, ErrBudget
	}
	now = now.UTC()
	var reservation string
	err = r.updateWithBudgetAdmission(ctx, now, []string{cycle}, &reservation, func(tx *bolt.Tx, external CoordinatedBudgetUsage) error {
		record, err = readTechnicalDiagnosis(tx, key)
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		day, c, active, err := callBudgetTx(tx, cycle, "diagnose", limits, now, external)
		if err != nil {
			return err
		}
		reservation, err = reserveCallTx(tx, cycle, "diagnose", now, day, c, active)
		if err != nil {
			return err
		}
		record = technicalDiagnosis{AttemptID: reservation, Deadline: now.Add(min(90*time.Second, 5*time.Minute-active))}
		reserved = true
		return aiPut(tx, technicalDiagnosesBucket, key, record)
	})
	return
}

func (r *Repository) finishTechnicalDiagnosis(ctx context.Context, key, id string, advice *technicalAdvice, usage Usage, now time.Time, confirm func() bool) (record technicalDiagnosis, err error) {
	err = r.update(ctx, func(tx *bolt.Tx) error {
		var err error
		record, err = readTechnicalDiagnosis(tx, key)
		if err != nil {
			return err
		}
		if record.AttemptID != id {
			return ErrEvidenceIntegrity
		}
		if record.Finished {
			return nil
		}
		if err := r.finishCallTx(tx, id, usage, now); err != nil {
			return err
		}
		// The caller checks only local witnesses. Recheck after waiting for
		// the writer, with no network or repository reentry in this callback.
		if advice != nil && !confirm() {
			advice = nil
		}
		record.Finished, record.Advice = true, advice
		return aiPut(tx, technicalDiagnosesBucket, key, record)
	})
	return
}

func (p *Pipeline) diagnoseTechnicalCause(ctx context.Context, t Task, s config.AISettings, key string, facts technicalCauseEvidence) (Task, error) {
	var record technicalDiagnosis
	err := p.Repository.view(ctx, func(tx *bolt.Tx) error {
		var err error
		record, err = readTechnicalDiagnosis(tx, key)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		if p.Ready != nil {
			if err := p.Ready(ctx, s, t.CycleID); err != nil {
				return p.modelError(t, err, s)
			}
		}
		current, settingsErr := p.Settings(ctx)
		if settingsErr != nil {
			return t, settingsErr
		}
		if !sameDecisionSettings(current, s, t.Target.MountID) || !p.technicalScopeCurrent(ctx) {
			return p.workerError(t, model.ErrVersionChanged)
		}
		var reserved bool
		record, reserved, err = p.Repository.reserveTechnicalDiagnosis(ctx, key, t.CycleID, s.Budgets, time.Now())
		if err == nil && reserved {
			var advice *technicalAdvice
			usage := Usage{Unknown: true}
			callCtx, stop, callErr := p.Repository.CallContext(ctx, record.AttemptID)
			if callErr == nil {
				var response model.AIResponse
				response, usage, callErr = p.Model.Decide(callCtx, DecisionRequest{Kind: "diagnose", technicalCause: &facts, checkTechnicalScope: p.VerifyTechnicalScope})
				if callErr == nil {
					if p.technicalScopeCurrent(ctx) {
						advice = sharedTechnicalAdvice(response)
					} else {
						callErr = &Error{Code: "policy_revoked"}
					}
				}
			}
			stop()
			var finishErr error
			record, finishErr = p.Repository.finishTechnicalDiagnosis(context.WithoutCancel(ctx), key, record.AttemptID, advice, usage, time.Now(), func() bool {
				current, err := p.Settings(ctx)
				return err == nil && sameDecisionSettings(current, s, t.Target.MountID) && p.technicalScopeCurrent(ctx)
			})
			if finishErr != nil {
				return t, finishErr
			}
			var api *Error
			if errors.As(callErr, &api) && api.Code == "policy_revoked" {
				return p.modelError(t, callErr, s)
			}
		}
	}
	if err != nil {
		if errors.Is(err, ErrBudget) || errors.Is(err, errEvaluationModelPriority) {
			return p.modelError(t, err, s)
		}
		return t, err
	}
	if err := ctx.Err(); err != nil {
		return t, err
	}
	current, err := p.Settings(ctx)
	if err != nil {
		return t, err
	}
	if !sameDecisionSettings(current, s, t.Target.MountID) || !p.technicalScopeCurrent(ctx) {
		return p.workerError(t, model.ErrVersionChanged)
	}
	now := time.Now()
	if !record.Finished && now.Before(record.Deadline) {
		t.NextAt = now.Add(time.Second)
		if record.Deadline.Before(t.NextAt) {
			t.NextAt = record.Deadline
		}
		t.LastError = "shared_diagnosis_pending"
		return t, nil
	}
	return useTechnicalDiagnosis(t, s, facts, record.Advice, p.CredentialEpoch, now), nil
}

func sameDecisionSettings(a, b config.AISettings, mount model.MountID) bool {
	return a.Revision == b.Revision && a.PolicyRevision == b.PolicyRevision && a.Mode == b.Mode &&
		ModelConfigurationEpoch(a) == ModelConfigurationEpoch(b) && slices.Contains(a.AllowedMounts, mount)
}

func useTechnicalDiagnosis(t Task, s config.AISettings, facts technicalCauseEvidence, advice *technicalAdvice, epoch string, now time.Time) Task {
	t.Response = nil
	t.ValidationFeedback = nil
	t.LastError = ""
	if advice != nil {
		t.Summary = advice.Summary
		t.Response = &model.AIResponse{SchemaVersion: "1", Kind: "diagnose", Assessment: advice.Assessment, Summary: advice.Summary}
	} else {
		t.Summary = "共用诊断未收到可用回执，按原同步记录核验。"
	}
	if s.Mode == "diagnose" {
		t.State = "completed"
		if advice == nil {
			t.Summary = "共用诊断未收到可用回执，已保留原始同步错误。"
			t.State, t.LastError = "stopped", "shared_diagnosis_unavailable"
		}
		return t
	}
	reason := externalWaitReason(facts.Cause)
	if s.Mode == "auto" && reason != WaitCredentials && reason != WaitPermission && (advice == nil || advice.Assessment == "needs_observation" || advice.Assessment == "repairable") {
		for _, action := range facts.ReadOnly {
			// Only use a deterministic readback for a pending operation or
			// directory refresh. Other targets still need their own planning.
			if action.ID == "observe_pending_operation" && facts.Outcome == "dispatched_unconfirmed" ||
				action.ID == "refresh_directory" && facts.Outcome != "dispatched_unconfirmed" && facts.Outcome != "unknown" {
				expected := t.Capture.Expected
				t.Recovery = &model.AIRecoveryRequest{
					ActionID: uuid.NewString(), Expected: expected, FailureCause: facts.Cause,
					Action: model.AIRecoveryAction{DescriptorID: action.ID, DescriptorVersion: action.Version,
						Arguments: model.AIActionArgs{EntryID: expected.Target.EntryID}, ExpectedEffect: "verify this target through its implemented read-only capability"},
				}
				t.Recovery.ActionHash = RecoveryHash(*t.Recovery)
				t.State = "executing_recovery"
				return t
			}
		}
	}
	if advice != nil && advice.Assessment == "repairable" && reason != WaitCredentials && reason != WaitPermission {
		// The next phase gets fresh input, capabilities and a separate
		// per-target decision. Shared advice contributes no executable action.
		t.State = "recovering"
		return t
	}
	t.LastError = "external_condition"
	if t.OwnerKey == "" {
		t.State = "stopped"
		return t
	}
	t = waitForObservation(t, reason, now)
	if t.Wait.Reason == WaitCredentials || t.Wait.Reason == WaitPermission {
		t.Wait.Condition.CredentialEpoch = epoch
	}
	return t
}
