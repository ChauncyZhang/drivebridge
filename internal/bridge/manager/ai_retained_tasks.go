package manager

import (
	"context"
	"errors"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

func (m *Manager) retainedHistoricalAIRepositories(ctx context.Context, currentRoot string) (AIRootRoster, []AIRootInventoryState, error) {
	roster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return AIRootRoster{}, nil, err
	}
	var retained []AIRootInventoryState
	for _, original := range roster.Roots {
		if sameAIPath(original.ConfigFile, m.ConfigFile()) && !sameAIPath(original.Root, currentRoot) {
			retained = append(retained, original)
		}
	}
	return roster, retained, nil
}

func (m *Manager) retainedHistoricalAITask(ctx context.Context, repo *ai.Repository, id string) (ai.Task, error) {
	identity, err := repo.ProtectionIdentity(ctx)
	if errors.Is(err, ai.ErrRepositoryProtectionRequired) || !validID(id) {
		return ai.Task{}, ai.ErrNotFound
	}
	if err != nil {
		return ai.Task{}, err
	}
	roster, retained, err := m.retainedHistoricalAIRepositories(ctx, identity.Root)
	if err != nil {
		return ai.Task{}, err
	}
	var found *ai.Task
	for _, original := range retained {
		var task *ai.Task
		for range 2 {
			task, err = m.readRetainedHistoricalAITask(ctx, original, roster.Instance, id)
			if !errors.Is(err, model.ErrVersionChanged) || ctx.Err() != nil {
				break
			}
		}
		if err != nil {
			return ai.Task{}, err
		}
		if task != nil {
			if task.ID != id || found != nil {
				return ai.Task{}, ErrAIRootRosterIntegrity
			}
			found = task
		}
	}
	if found == nil {
		return ai.Task{}, ai.ErrNotFound
	}
	return *found, nil
}

func (m *Manager) readRetainedHistoricalAITask(ctx context.Context, original AIRootInventoryState, installation, id string) (*ai.Task, error) {
	observed, err := m.observeRetainedAIRoot(ctx, original)
	if err != nil {
		return nil, err
	}
	if observed.Header.ChargeInstallation != installation || observed.Header.Scope == nil {
		return nil, ErrAIRootRosterIntegrity
	}
	if !observed.Header.HasTasks {
		return nil, nil
	}
	req := ai.RepositoryTaskRequest{Bootstrap: ai.RepositoryBootstrapRequest{Root: original.Root, ConfigID: hashConfig(original.ConfigFile),
		Fence: observed.Header.Fence, ExpectedSource: original.Source}, Snapshot: observed.Header, ID: id}
	if observed.Offline {
		return ai.ReadRepositorySnapshotTask(ctx, req)
	}
	ep, key, err := readAIEndpointAt(original.Root, original.ConfigFile)
	if err != nil || ep.InstanceID != observed.RunnerInstance {
		return nil, errors.Join(ErrInstanceChanged, err)
	}
	var task *ai.Task
	if err := callEndpoint(ctx, ep, key, "/bootstrap/task", req, &task); err != nil {
		return nil, err
	}
	after, afterKey, err := readAIEndpointAt(original.Root, original.ConfigFile)
	if err != nil || after != ep || afterKey != key {
		return nil, errors.Join(ErrInstanceChanged, err)
	}
	return task, nil
}

// Each pass advances one root; the repository's own bounded cursor advances
// the original task inventory. A live historical owner still reconciles itself.
func (m *Manager) reconcileRetainedHistoricalAI(ctx context.Context, currentRoot string, after *string) error {
	roster, retained, err := m.retainedHistoricalAIRepositories(ctx, currentRoot)
	if err != nil || len(retained) == 0 {
		return err
	}
	original := retained[0]
	for _, candidate := range retained {
		if aiRosterRootKey(candidate.ConfigFile, candidate.Root) > *after {
			original = candidate
			break
		}
	}
	*after = aiRosterRootKey(original.ConfigFile, original.Root)
	release, err := m.startLease(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	observed, err := m.observeRetainedAIRoot(ctx, original)
	if err != nil || !observed.Offline || !observed.Header.HasTasks {
		return err
	}
	if observed.Header.Scope == nil || observed.Header.ChargeInstallation != roster.Instance {
		return ErrAIRootRosterIntegrity
	}
	scope := chargeScopeForOriginal(AIRootCandidate{ConfigFile: original.ConfigFile}, observed.Header)
	repo, err := ai.OpenProtectedRepository(ctx, original.Root, scope, m.domain,
		ai.RepositoryOptions{ExpectedBootstrap: &observed.Header, ChargeInstallation: roster.Instance})
	if err != nil {
		return err
	}
	release()
	release = nil
	err = m.reconcileOriginalAITargets(ctx, repo, original.Root, true)
	return errors.Join(err, repo.Close())
}
