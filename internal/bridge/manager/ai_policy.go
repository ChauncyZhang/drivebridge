package manager

import (
	"context"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/platform"
)

// Share the settings writer's lock only through local dispatch acceptance.
// Neither model nor cloud calls run inside this critical section.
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

func (m *Manager) withCurrentAISettings(ctx context.Context, fn func(config.AISettings) error) error {
	return m.withAIConfigAdmission(ctx, func() error {
		s, err := config.LoadAISettings(config.AISettingsPath(m.ConfigFile()))
		if err != nil {
			return err
		}
		return fn(s)
	})
}

// Acquire repository account protection before the settings lock. The caller
// finishes authenticated worker reads before entering this local transaction.
func (m *Manager) withAIQueueSettings(ctx context.Context, repo *ai.Repository, fn func(context.Context, config.AISettings) error) error {
	ctx, release, err := repo.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	return m.withCurrentAISettings(ctx, func(s config.AISettings) error { return fn(ctx, s) })
}
