package manager

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
)

// Called only after accepting a complete, current authenticated worker page.
// A stale cursor, failed IPC or user-stopped worker cannot produce this event.
// Queue admission is followed by a fresh worker capture before any model/write.
func (m *Manager) wakeAIBudgetTasks(ctx context.Context, repo *ai.Repository, scope ai.FailureScope) error {
	settings, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
	if err != nil {
		return err
	}
	if settings.Mode == "off" || !aiMountAllowed(settings, scope.MountID) {
		return nil
	}
	event := ai.WakeEvent{Scope: scope, Mode: settings.Mode, MountRunning: true, PolicyRevision: settings.PolicyRevision, Budgets: settings.Budgets}
	for _, kind := range []string{"day_boundary", "budget_changed"} {
		event.Kind = kind
		if _, err := repo.WakeEligible(ctx, event, time.Now().UTC()); err != nil {
			return err
		}
	}
	return nil
}
