package manager

import (
	"context"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/platform"
)

// Share the settings writer's lock through local dispatch acceptance or the
// guarded process start. Neither model calls nor provider responses are awaited here.
func (m *Manager) withAIConfigAdmission(ctx context.Context, fn func() error) error {
	path := config.AISettingsPath(m.options.ConfigFile) + ".lock"
	if err := platform.CheckNoSymlinks(path); err != nil {
		return err
	}
	lock := flock.New(path)
	ok, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		return err
	}
	if !ok {
		return ctx.Err()
	}
	defer lock.Unlock()
	if err = platform.SecurePrivate(path, false); err != nil {
		return err
	}
	return fn()
}

func (m *Manager) withAIQueueSettings(ctx context.Context, repo *ai.Repository, fn func(context.Context, config.AISettings) error) error {
	release, err := m.startLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	return m.withAdmittedAIQueueSettings(ctx, repo.AdmitHistoryReferences, fn)
}

// The effective scope reads both configs. Keep both writers excluded through
// the local publication, after lifecycle and account protection.
func (m *Manager) withAdmittedAIQueueSettings(ctx context.Context, admit func(context.Context) (context.Context, func(), error), fn func(context.Context, config.AISettings) error) error {
	ctx, release, err := admit(ctx)
	if err != nil {
		return err
	}
	defer release()
	unlock, err := m.configWriterLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return m.withAIConfigAdmission(ctx, func() error {
		s, err := m.loadAISettings(ctx)
		if err != nil {
			return err
		}
		return fn(ctx, s)
	})
}

// Serialize queue publication with an explicit desktop/CLI user stop. Worker
// actions and RPCs that enter settings must finish before these locks.
func (m *Manager) withAIWorkerQueueSettings(ctx context.Context, repo *ai.Repository, fn func(context.Context, config.AISettings) error) error {
	return m.withAIWorkerQueueAdmission(ctx, repo.AdmitHistoryReferences, fn)
}

func (m *Manager) withAIWorkerQueueAdmission(ctx context.Context, admit func(context.Context) (context.Context, func(), error), fn func(context.Context, config.AISettings) error) error {
	release, err := m.startLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	unlock, err := m.desktopIntentLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return m.withAdmittedAIQueueSettings(ctx, admit, fn)
}

func (m *Manager) currentAIWorker(ctx context.Context, scope ai.FailureScope, observed endpoint) bool {
	if observed.InstanceID == "" || scope.MountID != observed.MountID {
		return false
	}
	spec, err := m.aiObservationSpec(ctx, scope.MountID)
	if err != nil || spec.Mount.Archived || spec.Profile.ID != scope.ProfileID || spec.Profile.IdentityHash != scope.IdentityHash {
		return false
	}
	current, _, err := readEndpointAt(spec.Paths.Root, scope.MountID, m.ConfigFile())
	if err != nil || current != observed {
		return false
	}
	if original, ok := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker); ok {
		state, err := m.readDesktopState()
		if err != nil || original.endpoint != observed || state != nil && !state.Desired[scope.MountID] {
			return false
		}
	}
	return workerInstanceRunning(spec.Paths.Root, observed.InstanceID)
}
