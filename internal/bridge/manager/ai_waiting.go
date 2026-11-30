package manager

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

// Called only after accepting a complete, current authenticated worker page.
// A stale cursor, failed IPC or user-stopped worker cannot produce this event.
// Queue admission is followed by a fresh worker capture before any model/write.
func (m *Manager) wakeAIBudgetTasks(ctx context.Context, repo *ai.Repository, scope ai.FailureScope, worker endpoint) error {
	return m.withAIWorkerQueueSettings(ctx, repo, func(ctx context.Context, settings config.AISettings) error {
		if settings.Mode == "off" || !aiMountAllowed(settings, scope.MountID) || !m.currentAIWorker(ctx, scope, worker) {
			return nil
		}
		_, original := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker)
		event := ai.WakeEvent{Scope: scope, Mode: settings.Mode, MountRunning: true, OriginalOnly: original, PolicyRevision: settings.PolicyRevision, Budgets: settings.Budgets}
		now := time.Now().UTC()
		for _, kind := range []string{"day_boundary", "budget_changed", "model_retry_after"} {
			event.Kind = kind
			if _, err := repo.WakeEligible(ctx, event, now); err != nil {
				return err
			}
		}
		if settings.Endpoint != "" && settings.Model != "" && settings.SecretRef != "" && config.ValidateAISettings(settings) == nil {
			event.Kind, event.Epoch, event.ModelConfigured = "model_configuration_changed", ai.ModelConfigurationEpoch(settings), true
			_, err := repo.WakeEligible(ctx, event, now)
			return err
		}
		return nil
	})
}

// A complete authenticated inventory permits bounded observation, not a
// mutation. Unchanged failures stay parked without another model invocation.
func (m *Manager) wakeAIObservedTasks(ctx context.Context, repo *ai.Repository, scope ai.FailureScope, worker endpoint, now time.Time) error {
	settings, err := m.loadAISettings(ctx)
	if err != nil {
		return err
	}
	spec, err := m.aiObservationSpec(ctx, scope.MountID)
	if err != nil {
		return err
	}
	if spec.Profile.ID != scope.ProfileID || spec.Profile.IdentityHash != scope.IdentityHash {
		return ErrInstanceChanged
	}
	tasks, err := repo.ObservationCandidates(ctx, scope, now, 8)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if ctx.Err() != nil {
			return nil
		}
		passive := ai.PassiveReceipt(t)
		if !passive && (settings.Mode != "auto" && settings.Mode != "diagnose" || !aiMountAllowed(settings, scope.MountID) || worker.InstanceID == "") {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		epoch := ""
		if passive {
			// Worker availability only enables querying the original receipt.
			// No content capture, model configuration or new action is needed.
			err = m.call(callCtx, scope.MountID, "/status", nil, nil)
		} else {
			var capture model.AICapture
			var current endpoint
			var key string
			current, key, err = readEndpointAt(spec.Paths.Root, scope.MountID, m.ConfigFile())
			if err == nil && current != worker {
				err = ErrInstanceChanged
			}
			if err == nil {
				err = callEndpoint(callCtx, current, key, "/ai/capture", t.Target, &capture)
			}
			if err == nil && !sameAIObservationTarget(t.Target, capture.Expected.Target) {
				err = ErrInstanceChanged
			}
			if err == nil && now.Before(ai.RetryAfterDeadline(capture.Failure)) {
				cancel()
				continue
			}
			epoch = ai.CaptureEpoch(capture)
		}
		cancel()
		if err != nil {
			continue
		}
		_, original := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker)
		event := ai.WakeEvent{Scope: scope, OwnerKey: t.OwnerKey, TaskID: t.ID, TaskRevision: t.Revision, Kind: t.Wait.Condition.Event, Epoch: epoch, MountRunning: true, OriginalOnly: original}
		if !passive && (t.Wait.Reason == ai.WaitCredentials || t.Wait.Reason == ai.WaitPermission) && t.Wait.Condition.CredentialEpoch != "" {
			current, err := m.aiCredentialEpoch(ctx, spec.Profile)
			if err != nil {
				continue
			}
			if current != ai.CredentialEpochUnobserved && current != t.Wait.Condition.CredentialEpoch {
				event.Kind, event.CredentialEpoch = "credentials_changed", current
			}
		}
		withAdmission := m.withAIQueueSettings
		if !passive {
			withAdmission = m.withAIWorkerQueueSettings
		}
		if err := withAdmission(ctx, repo, func(ctx context.Context, current config.AISettings) error {
			if !passive && (current.Mode == "off" || !aiMountAllowed(current, scope.MountID) || !m.currentAIWorker(ctx, scope, worker)) {
				return nil
			}
			event.Mode, event.PolicyRevision, event.Budgets = current.Mode, current.PolicyRevision, current.Budgets
			_, err := repo.WakeEligible(ctx, event, now)
			return err
		}); err != nil {
			return err
		}
	}
	return m.wakeAISharedCooldowns(ctx, repo, scope, worker, now, settings, spec)
}

func sameAIObservationTarget(want, got model.AITarget) bool {
	return want.MountID == got.MountID && want.EntryID == got.EntryID && want.Type == got.Type && want.ProfileID == got.ProfileID && want.RepositoryID == got.RepositoryID && want.NamespaceID == got.NamespaceID && (want.JobID == "" || want.JobID == got.JobID) && (want.ConflictID == "" || want.ConflictID == got.ConflictID)
}
