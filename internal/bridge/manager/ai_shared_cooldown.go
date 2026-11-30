package manager

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type workerCooldownContextKey struct{}

type observedSharedCooldown struct {
	authority ai.SharedCooldownScope
	scope     ai.FailureScope
	worker    endpoint
	profile   model.Profile
	epoch     string
}

func (m *Manager) providerCooldownScope(ctx context.Context, spec mountSpec, instance string) string {
	settings, err := m.loadAISettings(ctx)
	if err != nil || settings.Mode == "off" || !aiMountAllowed(settings, spec.Mount.ID) || spec.Mount.Archived {
		return ""
	}
	epoch, err := m.aiCredentialEpoch(ctx, spec.Profile)
	if err != nil {
		return ""
	}
	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: spec.Mount.ID, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	return ai.SharedCooldownDispatchScope(scope, settings, epoch, instance)
}

func (m *Manager) observeSharedCooldown(ctx context.Context, settings config.AISettings, spec mountSpec, scope ai.FailureScope, worker endpoint, key string) (observedSharedCooldown, bool) {
	if settings.Mode == "off" || !aiMountAllowed(settings, scope.MountID) || spec.Mount.Archived || key == "" ||
		worker.InstanceID == "" || spec.Profile.ID != scope.ProfileID || spec.Profile.IdentityHash != scope.IdentityHash {
		return observedSharedCooldown{}, false
	}
	epoch, err := m.aiCredentialEpoch(ctx, spec.Profile)
	if err != nil || epoch == ai.CredentialEpochUnobserved {
		return observedSharedCooldown{}, false
	}
	var capabilities []ai.ActionDescriptor
	if err = callEndpoint(ctx, worker, key, "/ai/descriptors", nil, &capabilities); err != nil {
		return observedSharedCooldown{}, false
	}
	return observedSharedCooldown{
		authority: ai.NewSharedCooldownScope(scope, settings, epoch, capabilities, worker.InstanceID),
		scope:     scope, worker: worker, profile: spec.Profile, epoch: epoch,
	}, true
}

func (m *Manager) currentSharedCooldown(ctx context.Context, observed observedSharedCooldown, settings config.AISettings) bool {
	if !aiMountAllowed(settings, observed.scope.MountID) || !observed.authority.MatchesSettings(settings) || !m.currentAIWorker(ctx, observed.scope, observed.worker) {
		return false
	}
	epoch, err := m.aiCredentialEpoch(ctx, observed.profile)
	return err == nil && epoch == observed.epoch
}

func (m *Manager) acceptAIMountFailurePage(ctx context.Context, repo *ai.Repository, spec mountSpec, scope ai.FailureScope, ep endpoint, key string, page model.AIFailurePage) (ai.IntakeResult, error) {
	if original, ok := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker); ok {
		if original.endpoint != ep || !m.currentAIWorker(ctx, scope, ep) {
			return ai.IntakeResult{}, ErrInstanceChanged
		}
		return repo.ObserveRetainedFailurePage(ctx, scope, page)
	}
	now := time.Now().UTC()
	for _, item := range page.Items {
		if ai.ProviderCooldownDeadline(item.Failure, now).IsZero() {
			continue
		}
		settings, err := m.loadAISettings(ctx)
		if err != nil {
			break
		}
		probe, cancel := context.WithTimeout(ctx, time.Second)
		observed, ok := m.observeSharedCooldown(probe, settings, spec, scope, ep, key)
		cancel()
		if !ok {
			break
		}
		return repo.AcceptFailurePageWithCooldown(ctx, scope, page, observed.authority, now, func(ctx context.Context) bool {
			current, err := m.loadAISettings(ctx)
			return err == nil && m.currentSharedCooldown(ctx, observed, current)
		})
	}
	return repo.AcceptFailurePage(ctx, scope, page, 0)
}

func (m *Manager) taskSharedCooldown(ctx context.Context, repo *ai.Repository, t ai.Task, settings config.AISettings, now time.Time, spec mountSpec) (time.Time, error) {
	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: spec.Mount.ID, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	relevant, err := repo.HasCurrentRateLimit(ctx, t, scope)
	if err != nil || !relevant {
		return time.Time{}, err
	}
	ep, key, err := readEndpointAt(spec.Paths.Root, spec.Mount.ID, m.ConfigFile())
	if err != nil {
		return time.Time{}, nil
	}
	observed, ok := m.observeSharedCooldown(ctx, settings, spec, scope, ep, key)
	if !ok {
		return time.Time{}, nil
	}
	current, err := m.loadAISettings(ctx)
	if err != nil || !m.currentSharedCooldown(ctx, observed, current) {
		return time.Time{}, nil
	}
	return repo.SharedCooldownForTask(ctx, t, observed.authority, now)
}

func (m *Manager) wakeAISharedCooldowns(ctx context.Context, repo *ai.Repository, scope ai.FailureScope, worker endpoint, now time.Time, settings config.AISettings, spec mountSpec) error {
	if settings.Mode == "off" || !aiMountAllowed(settings, scope.MountID) || worker.InstanceID == "" {
		return nil
	}
	tasks, err := repo.SharedCooldownCandidates(ctx, scope, now, 8)
	if err != nil || len(tasks) == 0 {
		return err
	}
	current, key, err := readEndpointAt(spec.Paths.Root, scope.MountID, m.ConfigFile())
	if err != nil || current != worker {
		return nil
	}
	check, cancel := context.WithTimeout(ctx, time.Second)
	observed, ready := m.observeSharedCooldown(check, settings, spec, scope, worker, key)
	cancel()
	if !ready {
		return nil
	}
	for _, task := range tasks {
		until, err := repo.SharedCooldownForTask(ctx, task, observed.authority, now)
		if err != nil {
			return err
		}
		if now.Before(until) {
			continue
		}
		err = m.withAIWorkerQueueSettings(ctx, repo, func(ctx context.Context, current config.AISettings) error {
			_, original := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker)
			event := ai.WakeEvent{Scope: scope, OwnerKey: task.OwnerKey, TaskID: task.ID, TaskRevision: task.Revision, Kind: ai.SharedCooldownEvent,
				Mode: current.Mode, PolicyRevision: current.PolicyRevision, Budgets: current.Budgets, MountRunning: true, OriginalOnly: original, SharedCooldown: &observed.authority,
				VerifyCooldown: func(ctx context.Context) bool { return m.currentSharedCooldown(ctx, observed, current) }}
			_, err := repo.WakeEligible(ctx, event, now)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}
