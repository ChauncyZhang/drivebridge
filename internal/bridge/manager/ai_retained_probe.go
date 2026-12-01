package manager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func (m *Manager) requestConnectionProbe(ctx context.Context, repo *ai.Repository) (task ai.Task, err error) {
	configID := hashConfig(m.ConfigFile())
	var original *retainedAITask
	if repo.SupportsRetainedConnectionProbes() {
		for attempt := 0; ; attempt++ {
			current, err := repo.ConnectionProbeOwner(ctx, configID)
			if err != nil {
				return task, err
			}
			if current == nil {
				current, err = repo.ExistingConnectionProbe(ctx, configID)
				if err != nil {
					return task, err
				}
			}
			if current != nil {
				original = nil
				break
			}
			original, err = m.findRetainedConnectionProbe(ctx, repo, "", false, true)
			if err != nil {
				return task, err
			}
			if original == nil || original.task.State != "completed" && original.task.Target.Type != "" {
				break
			}
			task, err = m.refreshRetainedConnectionProbe(ctx, repo, *original)
			if !retryRetainedProbeRead(err) || attempt == 4 || ctx.Err() != nil {
				return publicAITask(task), err
			}
			select {
			case <-ctx.Done():
				return ai.Task{}, ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
	}

	err = m.withAIQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
		if s.Mode == "off" {
			return ErrUnavailable
		}
		if repo.SupportsConnectionProbes() {
			if original != nil {
				current, err := repo.ConnectionProbeOwner(ctx, configID)
				if err != nil {
					return err
				}
				if current == nil {
					task = original.task
					return nil
				}
			}
			task, err = repo.EnqueueConnectionProbe(ctx, configID, s)
			return err
		}
		if len(s.AllowedMounts) == 0 {
			return ErrUnavailable
		}
		target := model.AITarget{MountID: s.AllowedMounts[0], DiagnosticCycle: fmt.Sprintf("probe:%d", s.Revision)}
		task, err = repo.EnqueueWithLimit(ctx, target, "probe", fmt.Sprint(s.Revision), s.Budgets.QueueSize)
		return err
	})
	return publicAITask(task), err
}

func (m *Manager) refreshRetainedConnectionProbe(ctx context.Context, current *ai.Repository, original retainedAITask) (task ai.Task, err error) {
	if !original.observed.Offline {
		req := original.request
		req.ID, req.ConfigProbe, req.AllowLegacyProbe = original.task.ID, false, false
		err = callRetainedAI(ctx, original.root, original.observed, "/bootstrap/refresh-probe", req, &task)
		if err == nil && !ai.SameConnectionProbeOwner(task, original.task) {
			err = ErrAIRootRosterIntegrity
		}
		return task, err
	}
	release, err := m.startLease(ctx)
	if err != nil {
		return task, err
	}
	defer release()
	repo, err := m.openOfflineRetainedAI(ctx, original.root, original.observed)
	if err != nil {
		return task, err
	}
	defer func() { err = errors.Join(err, repo.Close()) }()
	err = m.withAdmittedAIQueueSettings(ctx, repo.AdmitHistoryReferences, func(ctx context.Context, s config.AISettings) error {
		configID := hashConfig(m.ConfigFile())
		if owner, err := current.ConnectionProbeOwner(ctx, configID); err != nil || owner != nil {
			return errors.Join(err, model.ErrVersionChanged)
		}
		task, err = enqueueBoundConnectionProbe(ctx, repo, configID, s, original.task)
		return err
	})
	return
}

func enqueueBoundConnectionProbe(ctx context.Context, repo *ai.Repository, configID string, settings config.AISettings, expected ai.Task) (ai.Task, error) {
	if settings.Mode == "off" {
		return ai.Task{}, ErrUnavailable
	}
	owner, err := repo.AdoptConnectionProbe(ctx, configID, settings, expected)
	if err != nil {
		return ai.Task{}, err
	}
	// A legacy completion may have just acquired its index. Reuse the same
	// guarded entrypoint to apply the ordinary cached-result check.
	if expected.Target.Type == "" && owner.State == "completed" {
		return repo.AdoptConnectionProbe(ctx, configID, settings, owner)
	}
	return owner, nil
}

// A retained probe remains visible while its original repository temporarily
// owns the task. A blocked historical observation must not hide current work.
func (m *Manager) visibleRetainedConnectionProbe(ctx context.Context, repo *ai.Repository) *ai.Task {
	if !repo.SupportsRetainedConnectionProbes() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	current, err := repo.ConnectionProbeOwner(ctx, hashConfig(m.ConfigFile()))
	if err != nil || current != nil {
		return nil
	}
	original, err := m.findRetainedConnectionProbe(ctx, repo, "", false, false)
	if err != nil || original == nil {
		return nil
	}
	task := publicAITask(original.task)
	return &task
}
