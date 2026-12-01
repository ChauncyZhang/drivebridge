package manager

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

// Use the current runner's single scheduler and rotate retained roots. Idle
// rounds only observe periodically; due phases proceed on the next normal tick.
func (m *Manager) retainedAITicker(currentRoot string, current *ai.Repository, secrets *platform.AISecrets, retainedWork *sync.Mutex) func(context.Context) {
	var after string
	var nextScan time.Time
	return func(ctx context.Context) {
		if time.Now().Before(nextScan) || !retainedWork.TryLock() {
			return
		}
		defer retainedWork.Unlock()
		advanced, _ := m.tickRetainedAI(ctx, currentRoot, &after, current, secrets)
		if !advanced {
			nextScan = time.Now().Add(10 * time.Second)
		}
	}
}

func (m *Manager) tickRetainedAI(ctx context.Context, currentRoot string, after *string, current *ai.Repository, secrets *platform.AISecrets) (advanced bool, err error) {
	scanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = m.withRetainedHistoricalAI(scanCtx, currentRoot, after, func(original AIRootInventoryState, repo, coordinated *ai.Repository) error {
		workers, wakeErr := m.reconcileRetainedAIWaits(scanCtx, coordinated, original.Root)
		stores := make(map[model.MountID]ai.RetainedWork, len(workers))
		for mount, worker := range workers {
			stores[mount] = ai.RetainedWork{Store: ai.RetainedStore{Scope: retainedAIWorkerScope(worker), Source: worker.storeSource}, Active: worker.active && wakeErr == nil}
		}
		var due []ai.Task
		if len(stores) > 0 {
			var err error
			due, err = coordinated.RetainedDueTasks(scanCtx, time.Now(), 1, stores)
			if err != nil {
				return err
			}
		}
		phase := ctx
		var task ai.Task
		if len(due) != 0 {
			task = due[0]
			worker := workers[task.Target.MountID]
			store := stores[task.Target.MountID].Store
			phase = context.WithValue(ctx, retainedAIWorkerKey{}, worker)
			if !m.currentAIWorker(phase, store.Scope, worker.endpoint) {
				return nil
			}
			coordinated = coordinated.WithRetainedStore(store)
		} else {
			probe, err := m.readyRetainedConnectionProbe(scanCtx, current, coordinated, original.Root)
			if err != nil || probe == nil {
				return errors.Join(wakeErr, err)
			}
			task = *probe
		}
		runner := &ai.Runner{Repository: coordinated, Process: m.aiProcessor(coordinated, secrets),
			WithQueueAdmission: m.aiRunnerQueueAdmission(coordinated), BindQueueObservation: m.bindAIWorkerObservation,
			VerifyCaptureReferences: m.verifyAICaptureReferences,
			AfterCommit:             func(ctx context.Context, task ai.Task) { m.notifyAITask(ctx, coordinated, task) }}
		// The original writer remains reachable for quota/cancellation/status
		// during a model call, without offering public enqueue/settings there.
		stop, err := m.serveAIControl(original.Root, func(r *http.Request) (any, error) {
			switch r.URL.Path {
			case "/bootstrap/cancel-retained":
				if worker, ok := phase.Value(retainedAIWorkerKey{}).(retainedAIWorker); ok {
					r = r.WithContext(context.WithValue(r.Context(), retainedAIWorkerKey{}, worker))
				}
				return m.aiDispatch(r, repo, nil, runner)
			case "/bootstrap", "/bootstrap/inventory", "/bootstrap/task", "/bootstrap/refresh-probe", "/bootstrap/history-references", "/bootstrap/history-revision", "/bootstrap/cancel-before-dispatch", "/daily-charge", "/status":
				return m.aiDispatch(r, repo, nil, runner)
			default:
				return nil, ErrConfig
			}
		})
		if err != nil {
			return err
		}
		defer stop()
		cancel()
		advanced = true
		return runner.TickTask(phase, task)
	})
	return
}

func (m *Manager) readyRetainedConnectionProbe(ctx context.Context, current, repo *ai.Repository, originalRoot string) (task *ai.Task, err error) {
	err = m.withAIQueueSettings(ctx, repo, func(ctx context.Context, settings config.AISettings) error {
		if settings.Mode == "off" {
			return nil
		}
		now, configID := time.Now().UTC(), hashConfig(m.ConfigFile())
		if existing, err := current.ConnectionProbeOwner(ctx, configID); err != nil || existing != nil {
			return err
		}
		original, err := repo.ConnectionProbeOwner(ctx, configID)
		var unindexed bool
		if err == nil && original == nil {
			original, err = repo.ExistingConnectionProbe(ctx, configID)
			unindexed = original != nil
		}
		if err != nil || original == nil || original.CancellationRequested || original.State != "queued" && original.State != "waiting_condition" {
			return err
		}
		if existing, err := current.ExistingConnectionProbe(ctx, configID); err != nil || existing != nil {
			return err
		}
		if other, err := m.findRetainedConnectionProbe(ctx, current, originalRoot, true, true); err != nil || other != nil {
			return errors.Join(err, ErrAIRootRosterIntegrity)
		}
		if unindexed {
			if _, err := repo.AdoptConnectionProbe(ctx, configID, settings, *original); err != nil {
				return err
			}
		}
		if _, err := repo.WakeConnectionProbe(ctx, configID, settings, now); err != nil {
			return err
		}
		task, err = repo.RetainedConnectionProbe(ctx, configID, now)
		return err
	})
	return
}

func retainedAIWorkerScope(worker retainedAIWorker) ai.FailureScope {
	owner := worker.owner
	return ai.FailureScope{ConfigID: hashConfig(owner.ConfigFile), MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, IdentityHash: owner.Scope.IdentityHash}
}

func (m *Manager) callAIWorker(ctx context.Context, mount model.MountID, route string, input, output any) error {
	original, ok := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker)
	if !ok {
		return m.call(ctx, mount, route, input, output)
	}
	if original.owner.Scope.MountID != mount || !m.currentAIWorker(ctx, retainedAIWorkerScope(original), original.endpoint) {
		return ErrInstanceChanged
	}
	ep, key, err := readEndpointAt(original.owner.Root, mount, original.owner.ConfigFile)
	if err != nil || ep != original.endpoint {
		return errors.Join(ErrInstanceChanged, err)
	}
	return callEndpoint(ctx, ep, key, route, input, output)
}
