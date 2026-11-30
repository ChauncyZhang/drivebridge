package ai

import (
	"context"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const sharedCooldownBucket = "shared_cooldowns"
const SharedCooldownEvent = "shared_cooldown_elapsed"

type SharedCooldownScope struct {
	failureScope    FailureScope
	credentialEpoch string
	capabilities    string
	settings        string
	dispatchScope   string
}

// SharedCooldownDispatchScope binds new provider evidence to its originating
// worker, credential and effective policy without recording credentials.
func SharedCooldownDispatchScope(scope FailureScope, s config.AISettings, credentialEpoch, workerInstance string) string {
	if scope.ConfigID == "" || scope.MountID == "" || scope.ProfileID == "" || scope.IdentityHash == "" ||
		credentialEpoch == "" || credentialEpoch == CredentialEpochUnobserved || workerInstance == "" ||
		(s.Mode != "auto" && s.Mode != "diagnose") {
		return ""
	}
	return hashJSON([]any{"shared_cooldown_dispatch_v1", scope, s, credentialEpoch, workerInstance})
}

func NewSharedCooldownScope(scope FailureScope, s config.AISettings, credentialEpoch string, advertised []ActionDescriptor, workerInstance string) SharedCooldownScope {
	return SharedCooldownScope{
		failureScope: scope, credentialEpoch: credentialEpoch, capabilities: hashJSON(technicalCapabilities(advertised)),
		settings: hashJSON(s), dispatchScope: SharedCooldownDispatchScope(scope, s, credentialEpoch, workerInstance),
	}
}

func (s SharedCooldownScope) MatchesSettings(current config.AISettings) bool {
	return hashJSON(current) == s.settings
}

func providerCooldownFacts(f model.OnlineFailure) bool {
	if f.SchemaVersion != 1 || f.ID == "" || f.Cause != "rate_limited" || f.At.IsZero() || !technicalLabel(f.Operation, false) ||
		!technicalLabel(f.Phase, false) || !technicalLabel(f.Action, true) || !technicalAPICode(f.APICode) {
		return false
	}
	switch f.Outcome {
	case "not_dispatched", "rejected_verified", "dispatched_unconfirmed", "unknown":
		return f.CancelOrigin == "" || f.CancelOrigin == "phase_deadline"
	default:
		return false
	}
}

func ProviderCooldownDeadline(f model.OnlineFailure, now time.Time) time.Time {
	if !providerCooldownFacts(f) || f.At.After(now) || f.ProviderRetryAfterSeconds <= 0 ||
		f.RetryAfterSeconds < f.ProviderRetryAfterSeconds || !repositoryHash(f.ProviderRequestScope) || f.ProviderRequestStartedUnixNano <= 0 ||
		time.Unix(0, f.ProviderRequestStartedUnixNano).After(f.At) {
		return time.Time{}
	}
	f.RetryAfterSeconds = f.ProviderRetryAfterSeconds
	until := RetryAfterDeadline(f)
	if !now.Before(until) {
		return time.Time{}
	}
	return until
}

func (s SharedCooldownScope) key(f model.AIFailure) string {
	scope := s.failureScope
	if s.dispatchScope == "" || f.Target.MountID != scope.MountID || f.Target.ProfileID != scope.ProfileID ||
		f.Target.ConflictID != "" || !providerCooldownFacts(f.Failure) {
		return ""
	}
	switch f.Target.Type {
	case "file_entry", "directory_entry", "namespace_op":
	default:
		return ""
	}
	fact := f.Failure
	return hashJSON([]any{scope, s.credentialEpoch, s.capabilities, s.settings,
		f.Target.Type, fact.Operation, fact.Phase, fact.Cause, fact.APICode, fact.Outcome, fact.Action, fact.CancelOrigin})
}

type sharedCooldownRecord struct {
	Until       time.Time `json:"until"`
	Observed    time.Time `json:"observed"`
	Diagnostic  string    `json:"diagnostic_id"`
	Observation string    `json:"observation"`
}

type sharedCooldownObservation struct {
	scope   SharedCooldownScope
	at      time.Time
	confirm func(context.Context) bool
}

func (o sharedCooldownObservation) add(groups map[string]sharedCooldownRecord, fact model.AIFailure) {
	key := o.scope.key(fact)
	if key == "" {
		return
	}
	f := fact.Failure
	if f.ProviderRequestScope != o.scope.dispatchScope {
		return
	}
	if until := ProviderCooldownDeadline(f, o.at); until.After(groups[key].Until) {
		groups[key] = sharedCooldownRecord{Until: until, Observed: f.At, Diagnostic: f.ID, Observation: fact.EvidenceHash}
	}
}

func readSharedCooldown(tx *bolt.Tx, key string) (sharedCooldownRecord, error) {
	var row sharedCooldownRecord
	if err := aiGet(tx, sharedCooldownBucket, key, &row); err != nil {
		return row, err
	}
	if row.Observed.IsZero() || !row.Observed.Before(row.Until) || row.Diagnostic == "" || row.Observation == "" {
		return row, ErrEvidenceIntegrity
	}
	return row, nil
}

func extendSharedCooldowns(tx *bolt.Tx, candidates map[string]sharedCooldownRecord) error {
	for key, candidate := range candidates {
		stored, err := readSharedCooldown(tx, key)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if candidate.Until.After(stored.Until) {
			if err := aiPut(tx, sharedCooldownBucket, key, candidate); err != nil {
				return err
			}
		}
	}
	return nil
}

// The wait is bound to the task's current authenticated source, not the task's
// old snapshot or the other objects which supplied this provider window.
func (r *Repository) SharedCooldownForTask(ctx context.Context, t Task, scope SharedCooldownScope, now time.Time) (time.Time, error) {
	var until time.Time
	err := r.view(ctx, func(tx *bolt.Tx) error {
		var err error
		until, err = sharedCooldownForTaskTx(tx, t, scope, now)
		return err
	})
	return until, err
}

func sharedCooldownForTaskTx(tx *bolt.Tx, t Task, scope SharedCooldownScope, now time.Time) (time.Time, error) {
	f, found := currentTaskFailure(tx, t, scope.failureScope)
	if !found {
		return time.Time{}, nil
	}
	key := scope.key(f)
	if key == "" {
		return time.Time{}, nil
	}
	row, err := readSharedCooldown(tx, key)
	if errors.Is(err, ErrNotFound) {
		return time.Time{}, nil
	}
	if err != nil || !now.Before(row.Until) {
		return time.Time{}, err
	}
	return row.Until, nil
}

func (r *Repository) HasCurrentRateLimit(ctx context.Context, t Task, scope FailureScope) (bool, error) {
	var yes bool
	err := r.view(ctx, func(tx *bolt.Tx) error {
		fact, current := currentTaskFailure(tx, t, scope)
		yes = current && providerCooldownFacts(fact.Failure)
		return nil
	})
	return yes, err
}
