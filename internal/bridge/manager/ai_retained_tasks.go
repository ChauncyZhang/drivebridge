package manager

import (
	"context"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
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
	found, err := m.findRetainedHistoricalAITask(ctx, repo, id)
	return found.task, err
}

type retainedAITask struct {
	task     ai.Task
	root     AIRootInventoryState
	observed aiRepositoryBootstrapSnapshot
	request  ai.RepositoryTaskRequest
}

func (m *Manager) findRetainedHistoricalAITask(ctx context.Context, repo *ai.Repository, id string) (found retainedAITask, err error) {
	identity, err := repo.ProtectionIdentity(ctx)
	if errors.Is(err, ai.ErrRepositoryProtectionRequired) || !validID(id) {
		return found, ai.ErrNotFound
	}
	if err != nil {
		return found, err
	}
	roster, retained, err := m.retainedHistoricalAIRepositories(ctx, identity.Root)
	if err != nil {
		return found, err
	}
	for _, original := range retained {
		var candidate retainedAITask
		for range 2 {
			candidate, err = m.readRetainedHistoricalAITask(ctx, original, roster.Instance, ai.RepositoryTaskRequest{ID: id})
			if !errors.Is(err, model.ErrVersionChanged) || ctx.Err() != nil {
				break
			}
		}
		if err != nil {
			return retainedAITask{}, err
		}
		if candidate.task.ID != "" {
			if candidate.task.ID != id || found.task.ID != "" {
				return retainedAITask{}, ErrAIRootRosterIntegrity
			}
			found = candidate
		}
	}
	if found.task.ID == "" {
		return found, ai.ErrNotFound
	}
	return found, nil
}

func (m *Manager) readRetainedHistoricalAITask(ctx context.Context, original AIRootInventoryState, installation string, req ai.RepositoryTaskRequest) (out retainedAITask, err error) {
	observed, err := m.observeRetainedAIRoot(ctx, original)
	if err != nil {
		return out, err
	}
	if observed.Header.ChargeInstallation != installation || observed.Header.Scope == nil {
		return out, ErrAIRootRosterIntegrity
	}
	if !observed.Header.HasTasks {
		return out, nil
	}
	req.Bootstrap = ai.RepositoryBootstrapRequest{Root: original.Root, ConfigID: hashConfig(original.ConfigFile),
		Fence: observed.Header.Fence, ExpectedSource: original.Source}
	req.Snapshot = observed.Header
	var task *ai.Task
	if observed.Offline {
		task, err = ai.ReadRepositorySnapshotTask(ctx, req)
	} else {
		err = callRetainedAI(ctx, original, observed, "/bootstrap/task", req, &task)
	}
	if err != nil || task == nil {
		return out, err
	}
	return retainedAITask{task: *task, root: original, observed: observed, request: req}, nil
}

func (m *Manager) findRetainedConnectionProbe(ctx context.Context, repo *ai.Repository, excludeRoot string, onlyPending, includeLegacy bool) (*retainedAITask, error) {
	identity, err := repo.ProtectionIdentity(ctx)
	if err != nil {
		return nil, err
	}
	roster, roots, err := m.retainedHistoricalAIRepositories(ctx, identity.Root)
	if err != nil {
		return nil, err
	}
	var pending, finished *retainedAITask
	var multipleFinished bool
	for _, root := range roots {
		if excludeRoot != "" && sameAIPath(excludeRoot, root.Root) {
			continue
		}
		var candidate retainedAITask
		for attempt := 0; ; attempt++ {
			candidate, err = m.readRetainedHistoricalAITask(ctx, root, roster.Instance, ai.RepositoryTaskRequest{ConfigProbe: true, AllowLegacyProbe: includeLegacy})
			if !retryRetainedProbeRead(err) || attempt == 4 || ctx.Err() != nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
		if err != nil {
			return nil, err
		}
		if candidate.task.ID == "" {
			continue
		}
		if !candidate.task.CancellationRequested && (candidate.task.State == "queued" || candidate.task.State == "waiting_condition") {
			if pending != nil {
				return nil, ErrAIRootRosterIntegrity
			}
			pending = &candidate
		} else if !onlyPending {
			multipleFinished = multipleFinished || finished != nil
			finished = &candidate
		}
	}
	if pending != nil {
		return pending, nil
	}
	if multipleFinished {
		return nil, ErrAIRootRosterIntegrity
	}
	return finished, nil
}

func retryRetainedProbeRead(err error) bool {
	var response *Error
	return errors.Is(err, bolt.ErrTimeout) || errors.Is(err, model.ErrVersionChanged) || errors.Is(err, ErrInstanceChanged) ||
		errors.As(err, &response) && (response.Code == "version_changed" || response.Code == "instance_changed")
}

func callRetainedAI(ctx context.Context, original AIRootInventoryState, observed aiRepositoryBootstrapSnapshot, route string, input, output any) error {
	ep, key, err := readAIEndpointAt(original.Root, original.ConfigFile)
	if err != nil || ep.InstanceID != observed.RunnerInstance {
		return errors.Join(ErrInstanceChanged, err)
	}
	if err := callEndpoint(ctx, ep, key, route, input, output); err != nil {
		return err
	}
	after, afterKey, err := readAIEndpointAt(original.Root, original.ConfigFile)
	if err != nil || after != ep || afterKey != key {
		return errors.Join(ErrInstanceChanged, err)
	}
	return nil
}

func (m *Manager) cancelRetainedHistoricalAITask(ctx context.Context, repo *ai.Repository, id string) (out ai.Task, err error) {
	found, err := m.findRetainedHistoricalAITask(ctx, repo, id)
	if err != nil {
		return out, err
	}
	if !found.observed.Offline {
		err = callRetainedAI(ctx, found.root, found.observed, "/bootstrap/cancel-retained", found.request, &out)
		return out, err
	}
	release, err := m.startLease(ctx)
	if err != nil {
		return out, err
	}
	original, err := m.openOfflineRetainedAI(ctx, found.root, found.observed)
	release()
	if err != nil {
		return out, err
	}
	out, err = m.cancelOriginalRetainedTask(ctx, original, found.task)
	return out, errors.Join(err, original.Close())
}

func (m *Manager) cancelOriginalRetainedTask(ctx context.Context, repo *ai.Repository, task ai.Task) (ai.Task, error) {
	id, err := repo.RetainedIssuedRequest(ctx, task)
	if err != nil {
		return ai.Task{}, err
	}
	if id == "" {
		return repo.CancelOriginalBeforeDispatch(ctx, task.ID, task.Revision)
	}
	if _, active := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker); active {
		err = m.cancelAIRequest(ctx, task.Target.MountID, id)
	} else {
		err = m.recordAICancel(ctx, id)
	}
	if err != nil {
		return ai.Task{}, err
	}
	return repo.CancelOriginalAfterIssue(ctx, task.ID, task.Revision)
}

func (m *Manager) openOfflineRetainedAI(ctx context.Context, original AIRootInventoryState, observed aiRepositoryBootstrapSnapshot) (*ai.Repository, error) {
	scope := chargeScopeForOriginal(AIRootCandidate{ConfigFile: original.ConfigFile}, observed.Header)
	return ai.OpenProtectedRepository(ctx, original.Root, scope, m.domain,
		ai.RepositoryOptions{ExpectedBootstrap: &observed.Header, ChargeInstallation: observed.Header.ChargeInstallation})
}

// Each pass advances one root; the repository's own bounded cursor advances
// the original task inventory. A live historical owner still reconciles itself.
func (m *Manager) reconcileRetainedHistoricalAI(ctx context.Context, currentRoot string, after *string) error {
	return m.withRetainedHistoricalAI(ctx, currentRoot, after, func(original AIRootInventoryState, repo, coordinated *ai.Repository) error {
		_, ruleErr := m.reconcileRetiredRuleReadback(ctx, repo)
		passiveErr := m.reconcileOriginalAITargets(ctx, repo, original.Root, true)
		_, wakeErr := m.reconcileRetainedAIWaits(ctx, coordinated, original.Root)
		return errors.Join(ruleErr, passiveErr, wakeErr)
	})
}

func (m *Manager) withRetainedHistoricalAI(ctx context.Context, currentRoot string, after *string, visit func(AIRootInventoryState, *ai.Repository, *ai.Repository) error) error {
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
	repo, err := m.openOfflineRetainedAI(ctx, original, observed)
	if err != nil {
		return err
	}
	release()
	release = nil
	coordinated := repo.WithBudgetAdmission(func(ctx context.Context, request ai.CoordinatedBudgetRequest) (ai.CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return m.admitOriginalBudgets(ctx, original, repo, request)
	})
	return errors.Join(visit(original, repo, coordinated), repo.Close())
}
