package manager

import (
	"context"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

type aiHistoryObservation struct {
	scope     ai.FailureScope
	status    model.HistoryStatus
	observed  bool
	waitState string
}

func (m *Manager) collectAIHistoryObservation(ctx context.Context, repo *ai.Repository, mountScope ai.FailureScope, observations map[model.ProfileID]*aiHistoryObservation) error {
	historyScope := mountScope
	historyScope.MountID = ""
	historyScope.RepositoryID = "account-history"
	group := observations[historyScope.ProfileID]
	if group == nil {
		group = &aiHistoryObservation{scope: historyScope}
		observations[historyScope.ProfileID] = group
	}
	cursor, err := repo.FailureCursor(ctx, mountScope)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if cursor.State != "ready" && cursor.State != "scanning" && cursor.State != "indexing" {
		group.waitState = cursor.State
		return nil
	}
	var status model.HistoryStatus
	if err := m.call(ctx, mountScope.MountID, "/history/status", nil, &status); err != nil {
		if errors.Is(err, ErrConfig) {
			group.waitState = "waiting_upgrade"
		}
		if errors.Is(err, ErrInstanceChanged) {
			group.waitState = "waiting_identity"
		}
		return nil
	}
	group.observed = true
	pending, archived := group.status.Pending+status.Pending, group.status.Archived+status.Archived
	maint, last := group.status.MaintenanceError, group.status.LastError
	if status.MaintenanceError != "" {
		maint = status.MaintenanceError
	}
	if status.LastError != "" {
		last = status.LastError
	}
	over := group.status.OverBudget || status.OverBudget
	if group.status.State == "" || status.UsageAt.After(group.status.UsageAt) {
		group.status = status
	}
	group.status.Pending, group.status.Archived = pending, archived
	group.status.MaintenanceError, group.status.LastError, group.status.OverBudget = maint, last, over
	return nil
}

func (m *Manager) discoverAIHistoryFailures(ctx context.Context, repo *ai.Repository, observations map[model.ProfileID]*aiHistoryObservation, runners []*ai.Runner) error {
	for _, group := range observations {
		if !group.observed {
			state := group.waitState
			if state != "waiting_upgrade" && state != "waiting_identity" {
				state = "waiting_worker"
			}
			if err := noteAIFailureScan(ctx, repo, group.scope, state, "history_observation_unavailable"); err != nil {
				return err
			}
			continue
		}
		if ai.HistoryFailureCause(group.status) == "" && (group.status.UsageAt.IsZero() || time.Since(group.status.UsageAt) > 5*time.Minute) {
			if err := noteAIFailureScan(ctx, repo, group.scope, "waiting_service", "history_measurement_pending"); err != nil {
				return err
			}
			continue
		}
		page, err := repo.ObserveHistoryFailure(ctx, group.scope, group.status)
		if err != nil {
			return err
		}
		// History observations enter maintenance waiting, with no model slot.
		result, err := repo.AcceptFailurePage(ctx, group.scope, page, 0)
		if err != nil {
			return err
		}
		cancelAIPlanning(runners, result.ChangedTaskIDs)
	}
	return nil
}
