package manager

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type retainedAIWorkerKey struct{}

type retainedAIWorker struct {
	owner          ownership
	configuredRoot string
	endpoint       endpoint
	storeSource    string
	active         bool
}

func (m *Manager) aiObservationSpec(ctx context.Context, mount model.MountID) (mountSpec, error) {
	spec, err := m.spec(ctx, mount)
	if err != nil {
		return spec, err
	}
	if original, ok := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker); ok {
		if spec.Mount.Archived || original.owner.Scope != ownershipFor(m.ConfigFile(), spec).Scope ||
			!sameAIPath(spec.Paths.Root, original.configuredRoot) {
			return spec, ErrInstanceChanged
		}
		spec.Paths.Root, spec.Paths.VFS = original.owner.Root, original.owner.VFSRoot
	}
	return spec, nil
}

// The retained StateDir identifies a candidate owner. The protected Store
// source, current logical mount and worker's live instance establish authority.
func (m *Manager) retainedAIWorkerObservation(ctx context.Context, owner ownership, spec mountSpec) (retainedAIWorker, bool, error) {
	var out retainedAIWorker
	if spec.Mount.Archived || owner.Scope != ownershipFor(m.ConfigFile(), spec).Scope || sameAIPath(owner.Root, spec.Paths.Root) {
		return out, false, nil
	}
	ep, key, err := readEndpointAt(owner.Root, owner.Scope.MountID, owner.ConfigFile)
	if err != nil || !workerInstanceRunning(owner.Root, ep.InstanceID) {
		return out, false, nil
	}
	catalogue, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
	if err != nil {
		return out, false, err
	}
	for _, root := range catalogue.Roots {
		if root.Owner != owner || root.State != "ready" {
			continue
		}
		req := historyOwnerSnapshotRequest(owner, uuid.NewString(), root.Source)
		var proof model.HistoryProtectionSnapshot
		if err := callEndpoint(ctx, ep, key, "/history/protection-snapshot", req, &proof); err != nil {
			return out, false, err
		}
		if !validHistoryOwnerSnapshot(req, proof) || !workerInstanceRunning(owner.Root, ep.InstanceID) {
			return out, false, ErrInstanceChanged
		}
		return retainedAIWorker{owner: owner, configuredRoot: spec.Paths.Root, endpoint: ep, storeSource: root.Source}, true, nil
	}
	return out, false, nil
}

func (m *Manager) reconcileRetainedAIWaits(ctx context.Context, repo *ai.Repository, root string) (map[model.MountID]retainedAIWorker, error) {
	owners, err := m.owners(ctx)
	if err != nil {
		return nil, err
	}
	settings, err := m.loadAISettings(ctx)
	if err != nil {
		return nil, err
	}
	observations := map[model.MountID]retainedAIWorker{}
	var result error
	var scanned []ai.FailureScope
	stateDir := filepath.Dir(filepath.Dir(root))
	for _, owner := range owners {
		mount := owner.Scope.MountID
		if !sameAIPath(filepath.Dir(filepath.Dir(owner.Root)), stateDir) {
			continue
		}
		spec, err := m.spec(ctx, mount)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		original, ok, err := m.retainedAIWorkerObservation(ctx, owner, spec)
		if err != nil || !ok {
			result = errors.Join(result, err)
			continue
		}
		observed := context.WithValue(ctx, retainedAIWorkerKey{}, original)
		scope := retainedAIWorkerScope(original)
		if !m.currentAIWorker(observed, scope, original.endpoint) {
			continue
		}
		observations[mount] = original
		if settings.Mode == "off" || !aiMountAllowed(settings, mount) {
			continue
		}
		spec.Paths.Root, spec.Paths.VFS = owner.Root, owner.VFSRoot
		worker, err := m.discoverAIMountFailures(observed, repo, spec, scope, nil)
		if err == nil && worker == original.endpoint {
			scanned = append(scanned, scope)
			original.active = true
			observations[mount] = original
			err = m.wakeAIBudgetTasks(observed, repo, scope, worker)
			if err == nil {
				err = m.wakeAIObservedTasks(observed, repo, scope, worker, time.Now().UTC())
			}
		}
		result = errors.Join(result, err)
	}
	if len(scanned) == 0 {
		return observations, result
	}
	prepared, err := repo.PrepareOriginalSavedPlans(ctx, scanned)
	if err != nil {
		return observations, errors.Join(result, err)
	}
	err = m.withAIWorkerQueueSettings(ctx, repo, func(ctx context.Context, current config.AISettings) error {
		if current.Mode == "off" {
			return nil
		}
		var scopes []ai.FailureScope
		for _, worker := range observations {
			scope := retainedAIWorkerScope(worker)
			observed := context.WithValue(ctx, retainedAIWorkerKey{}, worker)
			if worker.active && aiMountAllowed(current, scope.MountID) && m.currentAIWorker(observed, scope, worker.endpoint) {
				scopes = append(scopes, scope)
			}
		}
		if len(scopes) == 0 {
			return nil
		}
		if err := repo.RequeueOriginalSavedPlans(ctx, prepared, scopes); err != nil {
			return err
		}
		return repo.PromoteRetainedFailureWaiting(ctx, current.Budgets.QueueSize, scopes)
	})
	return observations, errors.Join(result, err)
}
