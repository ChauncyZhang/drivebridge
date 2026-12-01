package ai

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type WaitReason string

const CredentialEpochUnobserved = "unobserved"

const (
	WaitDailyBudget     WaitReason = "daily_budget"
	WaitCycleBudget     WaitReason = "cycle_budget"
	WaitWorker          WaitReason = "worker"
	WaitService         WaitReason = "service"
	WaitCredentials     WaitReason = "credentials"
	WaitPermission      WaitReason = "permission"
	WaitObservation     WaitReason = "observation"
	WaitAIConfiguration WaitReason = "ai_configuration"
)

type ResumeCondition struct {
	CredentialEpoch string    `json:"credential_epoch,omitempty"`
	Event           string    `json:"event"`
	Epoch           string    `json:"epoch,omitempty"`
	NotBefore       time.Time `json:"not_before,omitempty"`
}

// WaitState is compact diagnostic history. It retains the original budget and
// operation identity across a restart or a later authorized policy change.
type WaitState struct {
	Reason      WaitReason       `json:"reason"`
	Condition   ResumeCondition  `json:"condition"`
	TaskID      string           `json:"task_id"`
	CycleID     string           `json:"cycle_id"`
	OwnerKey    string           `json:"owner_key"`
	EpisodeID   string           `json:"episode_id"`
	Target      model.AITarget   `json:"target"`
	Expected    model.AIExpected `json:"expected"`
	ResumeState string           `json:"resume_state"`
	LastError   string           `json:"last_error"`
	Since       time.Time        `json:"since"`
	ResumedAt   time.Time        `json:"resumed_at,omitempty"`
}

// WakeEvent must be produced from the manager's current authenticated scope,
// settings and runtime observation. A model response cannot supply this event.
// A changed epoch is evidence to recapture, not permission to dispatch a write.
type WakeEvent struct {
	ModelConfigured bool
	OriginalOnly    bool
	CredentialEpoch string
	Scope           FailureScope
	OwnerKey        string
	TaskID          string
	TaskRevision    uint64
	Kind            string
	Epoch           string
	Mode            string
	MountRunning    bool
	PolicyRevision  uint64
	Budgets         config.AIBudgets
	SharedCooldown  *SharedCooldownScope
	VerifyCooldown  func(context.Context) bool
}

func waitTask(t Task, reason WaitReason, condition ResumeCondition, now time.Time) Task {
	phase := t.State
	if t.Recovery != nil {
		phase = "verifying_recovery"
	} else if t.Apply != nil {
		phase = "verifying"
	}
	w := WaitState{Reason: reason, Condition: condition, TaskID: t.ID, CycleID: t.CycleID, OwnerKey: t.OwnerKey, EpisodeID: t.EpisodeID, Target: t.Target, ResumeState: phase, LastError: t.LastError, Since: now.UTC()}
	if t.Capture != nil {
		w.Expected = t.Capture.Expected
	}
	t.Wait, t.State, t.ResumeState, t.NextAt = &w, "waiting_condition", phase, time.Time{}
	return t
}

func wakeOwner(scope FailureScope, target model.AITarget) string {
	domain := ""
	switch target.Type {
	case "file_entry":
		domain = "file"
	case "directory_entry":
		domain = "directory"
	case "namespace_op":
		domain = "namespace"
	case "profile_history":
		domain = "history"
	}
	owner, err := failureOwner(scope, model.AIFailure{Target: target, Domain: domain})
	if err != nil {
		return ""
	}
	return owner
}

func waitMatches(t Task, event WakeEvent, now time.Time) bool {
	w := t.Wait
	if !boundWait(t, event.Scope) {
		return false
	}
	if event.OwnerKey != "" && event.OwnerKey != t.OwnerKey || event.TaskID != "" && event.TaskID != t.ID || event.TaskRevision != 0 && event.TaskRevision != t.Revision {
		return false
	}
	if !event.MountRunning || (event.Mode != "auto" && event.Mode != "diagnose" && !passiveReceipt(t)) {
		return false
	}
	if w.Reason == WaitAIConfiguration && !event.ModelConfigured {
		return false
	}
	shared := w.Condition.Event == SharedCooldownEvent
	if shared && (w.Reason != WaitService || passiveReceipt(t) || event.SharedCooldown == nil || event.SharedCooldown.failureScope != event.Scope) {
		return false
	}
	credentialsChanged := event.Kind == "credentials_changed" && (w.Reason == WaitCredentials || w.Reason == WaitPermission) && w.Condition.CredentialEpoch != "" && event.CredentialEpoch != "" && event.CredentialEpoch != CredentialEpochUnobserved && event.CredentialEpoch != w.Condition.CredentialEpoch
	if event.Kind != w.Condition.Event && !(w.Reason == WaitDailyBudget && event.Kind == "budget_changed") && !credentialsChanged {
		return false
	}
	if event.Kind == "budget_changed" && (w.Reason == WaitDailyBudget || w.Reason == WaitCycleBudget) {
		if !checkWaitingBudget(t.BudgetStop, event.Budgets) {
			return false
		}
	} else if !shared && now.Before(w.Condition.NotBefore) {
		return false
	}
	if !credentialsChanged && w.Condition.Epoch != "" && (event.Epoch == "" || event.Epoch == w.Condition.Epoch) {
		return false
	}
	return true
}

func checkWaitingBudget(stop *BudgetLimit, limits config.AIBudgets) bool {
	if stop == nil {
		return false
	}
	switch stop.Dimension {
	case "daily_calls":
		return int64(limits.DailyCalls) > stop.Limit
	case "cycle_calls":
		return int64(limits.CycleCalls) > stop.Limit
	case "learning_calls":
		return int64(limits.LearningCalls) > stop.Limit
	case "cycle_active_seconds":
		// The cap is fixed, but a completed reservation can release unused time.
		return true
	default:
		return false
	}
}

// The opaque fingerprint identifies actual connection settings, never the key
// bytes. A new key saved through settings already has a new SecretRef.
func ModelConfigurationEpoch(s config.AISettings) string {
	endpoint, err := config.NormalizeAIEndpoint(s.Endpoint)
	if err != nil {
		endpoint = s.Endpoint
	}
	return hashJSON([]string{"model_configuration_v1", endpoint, s.Model, s.SecretRef})
}

func boundWait(t Task, scope FailureScope) bool {
	w := t.Wait
	// Cancellation revokes execution. It still permits observing an already
	// admitted original receipt, whose only resume phase is verification.
	if t.CancellationRequested && (w == nil || w.Condition.Event != "receipt_observation" || !passiveReceipt(t)) {
		return false
	}
	return waitBelongsToTask(t) && t.OwnerKey != "" && wakeOwner(scope, t.Target) == t.OwnerKey
}

func waitBelongsToTask(t Task) bool {
	w := t.Wait
	return t.State == "waiting_condition" && w != nil && w.TaskID == t.ID && w.CycleID == t.CycleID && w.OwnerKey == t.OwnerKey && w.EpisodeID == t.EpisodeID && w.Target == t.Target
}

// ObservationCandidates claim read-only probes separately from completion
// proof checks. Neither probe changes task CAS or consumes a model attempt.
func (r *Repository) ObservationCandidates(ctx context.Context, scope FailureScope, now time.Time, limit int) ([]Task, error) {
	return r.claimReadOnlyChecks(ctx, now, limit, "wait:", func(t Task) bool {
		if !boundWait(t, scope) {
			return false
		}
		if now.Before(t.Wait.Condition.NotBefore) {
			return false
		}
		return t.Wait.Condition.Event == "capture_changed" || t.Wait.Condition.Event == "cooldown_elapsed" || t.Wait.Condition.Event == "worker_available" || t.Wait.Condition.Event == "receipt_observation" && passiveReceipt(t)
	})
}

// Shared windows use a separate read-only check allowance. An unexpired
// shared window cannot displace an original receipt or credential recheck.
func (r *Repository) SharedCooldownCandidates(ctx context.Context, scope FailureScope, now time.Time, limit int) ([]Task, error) {
	return r.claimReadOnlyChecks(ctx, now, limit, "cooldown:", func(t Task) bool {
		return boundWait(t, scope) && t.Wait.Condition.Event == SharedCooldownEvent && !passiveReceipt(t)
	})
}

// CaptureEpoch represents observed facts, excluding retry IDs, clocks and
// counters. Metadata journal hashes include those volatile fields, so their
// stable source digests and explicit failure facts are used instead.
func CaptureEpoch(c model.AICapture) string {
	expected := c.Expected
	expected.PolicyRevision = 0
	if c.RecoveryDomain != "" || c.Kind == model.KindFolder {
		expected.InputHash = ""
	}
	type source struct {
		Ref, Side, SHA256 string
		OriginalStart     int
		Complete          bool
	}
	sources := make([]source, 0, len(c.Sources))
	for _, s := range c.Sources {
		sources = append(sources, source{s.Ref, s.Side, s.SHA256, s.OriginalStart, s.Complete})
	}
	f := c.Failure
	return hashJSON([]any{expected, c.Kind, c.Status, c.RemoteFresh, c.PreCreate, c.RecoveryDomain, sources, c.Coverage, c.Protected,
		f.Operation, f.Phase, f.Cause, f.Outcome, f.Action, f.APICode, f.CancelOrigin})
}

func waitForObservation(t Task, reason WaitReason, now time.Time) Task {
	if t.Apply != nil || t.Recovery != nil {
		return waitTask(t, reason, ResumeCondition{Event: "receipt_observation"}, now)
	}
	if reason == WaitWorker {
		return waitTask(t, reason, ResumeCondition{Event: "worker_available"}, now)
	}
	epoch := ""
	if t.Capture != nil {
		epoch = CaptureEpoch(*t.Capture)
	}
	return waitTask(t, reason, ResumeCondition{Event: "capture_changed", Epoch: epoch}, now)
}

// An ambiguous creation does not establish a common version for a merge.
// Keep the original task available for authenticated evidence changes.
func waitOnUnprovenCreation(t Task, now time.Time) (Task, bool) {
	c := t.Capture
	if c == nil || t.Apply != nil || t.Recovery != nil || c.Expected.Target.JobID == "" || c.Expected.Target.ConflictID != "" ||
		c.Failure.Operation != "create" || c.Failure.Phase != "readback" || c.Failure.Cause != "content_mismatch" ||
		c.Failure.Outcome != "dispatched_unconfirmed" {
		return t, false
	}
	for _, source := range c.Sources {
		if source.Ref == "base" {
			return t, false
		}
	}
	t.LastError = "creation_merge_base_unverified"
	t.Summary = "云端候选内容与原提交不同。等待核验原对象和可供合并的共同版本。"
	if t.OwnerKey == "" {
		t.State = "stopped"
		return t, true
	}
	// Fresh intake rechecks entry-cycle admission when different evidence arrives.
	t.State = "queued"
	return waitForObservation(t, WaitObservation, now), true
}

func waitForBudget(t Task, limit BudgetLimit, now time.Time) Task {
	t.LastError = "budget_exhausted"
	t.BudgetStop = &limit
	if t.ID == "" || t.OwnerKey == "" && !t.connectionProbe || t.CycleID == "" {
		t.State = "stopped"
		return t
	}
	if t.State == "waiting_condition" && t.Wait != nil {
		t.State = t.Wait.ResumeState
		t.WaitHistory = append(t.WaitHistory, *t.Wait)
	}
	condition, reason := ResumeCondition{Event: "budget_changed"}, WaitCycleBudget
	if limit.Dimension == "daily_calls" {
		now = now.UTC()
		condition, reason = ResumeCondition{Event: "day_boundary", NotBefore: time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)}, WaitDailyBudget
	}
	return waitTask(t, reason, condition, now)
}

// RetryAfterDeadline saturates duration conversion. Capture may legitimately
// round the largest supported duration up by a second; it must not wrap into
// an already elapsed deadline at a consumer.
func RetryAfterDeadline(f model.OnlineFailure) time.Time {
	if f.RetryAfterSeconds <= 0 || f.At.IsZero() {
		return time.Time{}
	}
	d := time.Duration(1<<63 - 1)
	if f.RetryAfterSeconds <= int64(d/time.Second) {
		d = time.Duration(f.RetryAfterSeconds) * time.Second
	}
	return f.At.Add(d)
}

func waitOnCooldown(t Task, now time.Time) (Task, bool) {
	if t.OwnerKey == "" || t.Capture == nil {
		return t, false
	}
	until := RetryAfterDeadline(t.Capture.Failure)
	if !now.Before(until) {
		return t, false
	}
	t.LastError = "server_cooldown"
	return waitTask(t, WaitService, ResumeCondition{Event: "cooldown_elapsed", NotBefore: until}, now), true
}

func externalWaitReason(cause string) WaitReason {
	switch cause {
	case "auth_required", "credential_unavailable", "credentials_unavailable", "token_expired":
		return WaitCredentials
	case "permission_denied", "scope_missing":
		return WaitPermission
	case "connection_error", "transport_error", "tls_error", "network_error", "dns_error", "request_timeout", "service_unavailable", "rate_limited":
		return WaitService
	default:
		return WaitObservation
	}
}

// Original waits can reenter only through a fresh capture. Persisted requests
// and accepted actions stay with their original receipt reconciliation.
func (r *Repository) canReadmitOriginalWaitTx(tx *bolt.Tx, t Task, scope FailureScope, now time.Time) bool {
	if t.Wait == nil || t.Wait.ResumeState != t.ResumeState || t.Apply != nil || t.Recovery != nil ||
		t.Receipt != nil || t.Completed != nil || t.CompletedRecovery != nil || len(t.Previous) != 0 || len(t.RecoveryHistory) != 0 {
		return false
	}
	switch t.Wait.ResumeState {
	case "queued", "diagnosing", "planning", "recovering", "validating":
		fresh, ok := r.originalIntakeObservationTx(tx, t, scope)
		return ok && fresh.Target == t.Target && !now.Before(fresh.NotBefore) && !now.Before(RetryAfterDeadline(fresh.Failure))
	}
	return false
}

// WakeEligible never creates a task, cycle, request ID or model attempt. Active
// work returns through fresh capture; admitted operations only resume readback.
func (r *Repository) WakeEligible(ctx context.Context, event WakeEvent, now time.Time) (ids []string, err error) {
	if event.OriginalOnly && (r.protection == nil || r.protection.chargeFence == nil || r.budgetAdmission == nil) {
		return nil, ErrRepositoryProtectionRequired
	}
	if r.budgetAdmission == nil {
		return r.wakeEligible(ctx, event, now, true, CoordinatedBudgetUsage{})
	}
	cycles, passive, err := r.wakeCandidates(ctx, event, now)
	if err != nil {
		return nil, err
	}
	if len(cycles) > 0 {
		// Hold the original installation's ledger gate through queue publication,
		// without reserving an attempt or charging a model call.
		request := coordinatedBudgetRequest(now, false, cycles...)
		request.SeparateCycles = true
		err = r.withBudgetAdmission(ctx, request, func(ctx context.Context, used CoordinatedBudgetUsage, _ func(context.Context, string) error) error {
			var wakeErr error
			ids, wakeErr = r.wakeEligible(ctx, event, now, true, used)
			return wakeErr
		})
		if err == nil || !passive {
			return ids, err
		}
	}
	if passive {
		ids, passiveErr := r.wakeEligible(ctx, event, now, false, CoordinatedBudgetUsage{})
		return ids, errors.Join(err, passiveErr)
	}
	return []string{}, nil
}

func (r *Repository) wakeCandidates(ctx context.Context, event WakeEvent, now time.Time) (cycles []string, passive bool, err error) {
	seen := map[string]bool{}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		cursor := tx.Bucket([]byte("tasks")).Cursor()
		for _, raw := cursor.First(); raw != nil; _, raw = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var task Task
			if err := json.Unmarshal(raw, &task); err != nil {
				return err
			}
			if waitMatches(task, event, now) {
				if passiveReceipt(task) {
					passive = true
				} else if event.Budgets.QueueSize > 0 && task.CycleID != "" && !seen[task.CycleID] {
					cycles = append(cycles, task.CycleID)
					seen[task.CycleID] = true
				}
			}
		}
		return nil
	})
	return
}

func (r *Repository) wakeEligible(ctx context.Context, event WakeEvent, now time.Time, allowActive bool, used CoordinatedBudgetUsage) (ids []string, err error) {
	ids = []string{}
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		if event.Kind == SharedCooldownEvent && (event.VerifyCooldown == nil || !event.VerifyCooldown(ctx)) {
			return nil
		}
		active, err := r.countActiveFailureTasks(tx, "")
		if err != nil {
			return err
		}
		type change struct {
			before, after Task
			adopt         bool
		}
		var changes []change
		if err := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var t Task
			if err := json.Unmarshal(raw, &t); err != nil {
				return err
			}
			passive := passiveReceipt(t)
			if (!allowActive && !passive) || !waitMatches(t, event, now) {
				return nil
			}
			admitted, err := r.nativeTaskAdmittedTx(tx, t)
			if err != nil {
				return err
			}
			adopt := !admitted && !r.connectionProbeOwnedTx(tx, t)
			if event.OriginalOnly && !passive && (t.OriginalFailure == nil || t.OriginalFailure.Target != t.Target) {
				return nil
			}
			if (adopt || event.OriginalOnly && !passive) && !r.canReadmitOriginalWaitTx(tx, t, event.Scope, now) {
				return nil
			}
			if event.Kind == SharedCooldownEvent {
				until, err := sharedCooldownForTaskTx(tx, t, *event.SharedCooldown, now)
				if err != nil || now.Before(until) {
					return err
				}
				// A revoked group cannot erase the target's own provider
				// or producer backoff. Its original journal still owns it.
				if fact, found := currentTaskFailure(tx, t, event.Scope); found &&
					(now.Before(fact.NotBefore) || now.Before(RetryAfterDeadline(fact.Failure))) {
					return nil
				}
			}
			if !passive {
				if event.Budgets.QueueSize < 1 || active >= event.Budgets.QueueSize {
					return nil
				}
				kind := "diagnose"
				if t.Wait.ResumeState == "learning" {
					kind = "learn_rule"
				}
				budget := used
				if used.coordinated {
					cycle, covered := used.ByCycle[t.CycleID]
					if !covered {
						return nil
					}
					budget.CycleCalls, budget.LearningCalls, budget.CycleActive = cycle.Calls, cycle.LearningCalls, cycle.Active
				}
				if _, _, _, err := callBudgetTx(tx, t.CycleID, kind, event.Budgets, now, budget); err != nil {
					if errors.Is(err, ErrBudget) {
						var exhausted *BudgetError
						if errors.As(err, &exhausted) && budgetWaitChanged(t, exhausted.BudgetLimit, now) {
							old := t
							t = waitForBudget(t, exhausted.BudgetLimit, now)
							t.Revision++
							t.UpdatedAt = now.UTC()
							changes = append(changes, change{before: old, after: t})
						}
						return nil
					}
					return err
				}
				active++
			}
			old := t
			w := *t.Wait
			w.ResumedAt = now.UTC()
			t.WaitHistory = append(t.WaitHistory, w)
			t.Wait, t.ResumeState, t.NextAt = nil, "", now.UTC()
			if passive {
				t.State = w.ResumeState
			} else {
				t.State, t.Capture, t.Response, t.ValidationFeedback = "queued", nil, nil, nil
			}
			t.Revision++
			t.UpdatedAt = now.UTC()
			changes = append(changes, change{before: old, after: t, adopt: adopt})
			return nil
		}); err != nil {
			return err
		}
		for _, c := range changes {
			if c.adopt {
				if err := r.recordNativeTaskOriginTx(tx, c.after.ID, originalTaskAdopted); err != nil {
					return err
				}
			}
			if err := indexTaskTx(tx, c.after, &c.before); err != nil {
				return err
			}
			if err := aiPut(tx, "tasks", c.after.ID, c.after); err != nil {
				return err
			}
			if c.after.State != "waiting_condition" {
				ids = append(ids, c.after.ID)
			}
		}
		return nil
	})
	return
}

func budgetWaitChanged(t Task, limit BudgetLimit, now time.Time) bool {
	return t.BudgetStop == nil || t.BudgetStop.Dimension != limit.Dimension || t.BudgetStop.Limit != limit.Limit ||
		t.Wait.Reason == WaitDailyBudget && !now.Before(t.Wait.Condition.NotBefore)
}
