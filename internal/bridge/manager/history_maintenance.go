package manager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/diskusage"
)

func (m *Manager) HistoryPolicy(ctx context.Context, id model.ProfileID) (model.HistoryPolicy, error) {
	c, err := m.LoadConfig(ctx)
	if err != nil {
		return model.HistoryPolicy{}, err
	}
	for _, p := range c.Profiles {
		if p.ID == id {
			if p.History != nil {
				return *p.History, nil
			}
			return model.DefaultHistoryPolicy(), nil
		}
	}
	return model.HistoryPolicy{}, ErrConfig
}
func (m *Manager) SetHistoryPolicy(ctx context.Context, id model.ProfileID, p model.HistoryPolicy) error {
	if !p.Valid() {
		return ErrConfig
	}
	return m.admittedConfigUpdate(ctx, func(c *config.Config) error {
		for i := range c.Profiles {
			if c.Profiles[i].ID == id {
				c.Profiles[i].History = &p
				return nil
			}
		}
		return ErrConfig
	})
}
func (m *Manager) HistoryPin(ctx context.Context, profile model.ProfileID, id string, pin bool) error {
	release, err := m.startLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := m.historyRepository(ctx, profile)
	if err != nil {
		return err
	}
	return r.Pin(ctx, id, pin)
}
func (m *Manager) HistoryCompact(ctx context.Context, profile model.ProfileID) (history.CompactResult, error) {
	release, err := m.startLease(ctx)
	if err != nil {
		return history.CompactResult{}, err
	}
	defer release()
	var published history.CompactResult
	for {
		result, working, err := m.advanceHistoryMaintenance(ctx, profile, nil)
		if result.Epoch != "" {
			published = result
		}
		if err != nil || !working {
			if published.Epoch != "" {
				return published, err
			}
			return result, err
		}
	}
}

func (m *Manager) advanceHistoryMaintenance(ctx context.Context, profile model.ProfileID, report *model.HistoryMaintenanceStorage) (history.CompactResult, bool, error) {
	c, err := m.LoadConfig(ctx)
	if err != nil {
		return history.CompactResult{}, false, err
	}
	target, settings, err := m.historyMaintenanceBinding(c, profile)
	if err != nil {
		return history.CompactResult{}, false, err
	}
	r, err := m.historyRepositoryAt(ctx, target)
	if err != nil {
		return history.CompactResult{}, false, err
	}
	policy := history.RetentionPolicy{Keep: time.Duration(settings.KeepDays) * 24 * time.Hour,
		MinimumVersions: settings.MinimumVersions, MaxBytes: settings.MaxBytes}
	job, err := r.ResumeMaintenance(ctx, policy)
	if err != nil && !errors.Is(err, history.ErrMaintenancePolicyChanged) {
		return history.CompactResult{}, false, err
	}
	if job.ID == "" {
		initial, release, err := m.acquireHistoryMaintenanceSnapshot(ctx, target)
		if err != nil {
			return history.CompactResult{}, false, err
		}
		release()
		job, err = r.StartMaintenance(ctx, initial)
		if err != nil {
			return m.recoverHistoryMaintenanceSpace(ctx, r, target, err)
		}
		if job.Phase == "unchanged" {
			if report != nil {
				*report = job.Storage
			}
			return m.finishHistoryMaintenance(ctx, r, target, history.CompactResult{Retained: job.PlannedVersions}, report)
		}
	}
	if report != nil {
		*report = job.Storage
	}
	budget := history.MaintenanceBudget{MaxVersions: 32, MaxBytes: 16 << 20}
	next, err := r.StepMaintenance(ctx, job, budget)
	if err != nil {
		return m.recoverHistoryMaintenanceSpace(ctx, r, target, err)
	}
	if next.Phase != "ready_to_verify" {
		return history.CompactResult{}, true, nil
	}
	projection, err := m.prepareHistoryAIProjection(ctx, target)
	if err != nil {
		return history.CompactResult{}, false, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	var releaseSnapshot func()
	defer func() {
		if releaseSnapshot != nil {
			releaseSnapshot()
		}
	}()
	result, err := r.PublishMaintenance(ctx, next, func(owned context.Context) (history.RetentionPolicy, error) {
		policy, release, err := m.acquireHistoryMaintenanceWithAI(owned, target, projection)
		releaseSnapshot = release
		return policy, err
	})
	hadSnapshot := releaseSnapshot != nil
	if hadSnapshot {
		releaseSnapshot()
		releaseSnapshot = nil
	}
	if errors.Is(err, history.ErrMaintenancePolicyChanged) {
		// The next step rereads settings and acquires a fresh protection
		// snapshot before replacing the no-longer-authorized plan.
		return history.CompactResult{}, true, nil
	}
	if expanded, changed, expandErr := r.ExpandMaintenance(ctx, err); changed {
		if expandErr != nil {
			return m.recoverHistoryMaintenanceSpace(ctx, r, target, expandErr)
		}
		if expanded.Phase == "unchanged" {
			return m.finishHistoryMaintenance(ctx, r, target, history.CompactResult{Retained: expanded.PlannedVersions}, report)
		}
		return history.CompactResult{}, true, nil
	}
	if !hadSnapshot && errors.Is(err, history.ErrMaintenanceChanged) {
		progress, stepErr := r.StepMaintenance(ctx, next, budget)
		if stepErr == nil && progress.Phase != "ready_to_verify" {
			return history.CompactResult{}, true, nil
		}
	}
	if err != nil {
		return m.recoverHistoryMaintenanceSpace(ctx, r, target, err)
	}
	return m.finishHistoryMaintenance(ctx, r, target, result, report)
}

func (m *Manager) recoverHistoryMaintenanceSpace(ctx context.Context, r *history.Repository, target historyMaintenanceTarget, err error) (history.CompactResult, bool, error) {
	if errors.Is(err, history.ErrMaintenanceLowSpace) {
		result, working, cleanupErr := m.finishHistoryMaintenance(ctx, r, target, history.CompactResult{}, nil)
		if cleanupErr == nil && working {
			return result, true, nil
		}
		err = errors.Join(err, cleanupErr)
	}
	return history.CompactResult{}, false, err
}

func (m *Manager) finishHistoryMaintenance(ctx context.Context, r *history.Repository, target historyMaintenanceTarget, result history.CompactResult, report *model.HistoryMaintenanceStorage) (history.CompactResult, bool, error) {
	projection, err := m.prepareHistoryAIProjection(ctx, target)
	if err != nil {
		return result, false, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	historyDir := filepath.Join(target.StateDir, "history", string(target.Profile))
	var before diskusage.Info
	var beforeErr error
	if report != nil {
		before, beforeErr = diskusage.New(historyDir)
	}
	removed, err := r.ReclaimRetiredHistory(ctx, time.Now().UTC(), func(owned context.Context) (history.RetentionPolicy, func(), error) {
		return m.acquireHistoryMaintenanceWithAI(owned, target, projection)
	})
	if removed == 0 && err == nil {
		removed, err = r.ReclaimAbandonedMaintenance(ctx)
	}
	if removed == 0 && err == nil {
		removed, err = r.ReclaimUnreferencedAssets(ctx, time.Now().UTC())
	}
	if report != nil && removed > 0 && beforeErr == nil {
		if after, measureErr := diskusage.New(historyDir); measureErr == nil {
			report.RetirementMeasured = true
			report.FreeBeforeRetirement, report.FreeAfterRetirement = before.Available, after.Available
		}
	}
	return result, removed > 0 && err == nil, err
}
func (w *worker) maintainHistory(ctx context.Context) (string, bool) {
	root := filepath.Join(filepath.Dir(filepath.Dir(w.spec.Paths.Root)), "history", string(w.spec.Profile.ID))
	name := filepath.Join(root, "maintenance.json")
	if platform.CheckNoSymlinks(name) != nil {
		return "history_integrity", false
	}
	policy, err := w.manager.HistoryPolicy(ctx, w.spec.Profile.ID)
	if err != nil {
		return historyError(err), false
	}
	var last struct {
		At      time.Time                       `json:"at"`
		Policy  model.HistoryPolicy             `json:"policy"`
		Error   string                          `json:"error,omitempty"`
		Working bool                            `json:"working,omitempty"`
		Storage model.HistoryMaintenanceStorage `json:"storage,omitzero"`
	}
	if b, e := os.ReadFile(name); e == nil && len(b) < 16384 {
		if json.Unmarshal(b, &last) != nil {
			return "history_integrity", false
		}
		interval := 24 * time.Hour
		if last.Error != "" {
			interval = time.Hour
		}
		if last.Error == "history_low_space" {
			interval = time.Minute
		}
		if !last.Working && time.Since(last.At) >= 0 && time.Since(last.At) < interval && last.Policy == policy {
			w.mu.Lock()
			w.historyState.MaintenanceStorage = last.Storage
			w.mu.Unlock()
			return last.Error, false
		}
	}
	release, err := w.manager.startLease(ctx)
	if err != nil {
		return historyError(err), false
	}
	defer release()
	previousStorage := last.Storage
	last.Storage = model.HistoryMaintenanceStorage{}
	_, working, err := w.manager.advanceHistoryMaintenance(ctx, w.spec.Profile.ID, &last.Storage)
	if ctx.Err() != nil {
		return "", false
	}
	last.At = time.Now().UTC()
	last.Policy = policy
	last.Error = historyError(err)
	last.Working = working
	var space *history.MaintenanceSpaceError
	if errors.As(err, &space) {
		last.Storage = space.Storage
	}
	if !last.Storage.RetirementMeasured && previousStorage.RetirementMeasured {
		last.Storage.RetirementMeasured = true
		last.Storage.FreeBeforeRetirement, last.Storage.FreeAfterRetirement = previousStorage.FreeBeforeRetirement, previousStorage.FreeAfterRetirement
	}
	if e := atomicJSON(name, last); e != nil {
		return historyError(e), false
	}
	w.mu.Lock()
	w.historyState.MaintenanceStorage = last.Storage
	w.mu.Unlock()
	return last.Error, working
}

func (m *Manager) historyUsage(ctx context.Context, profile model.ProfileID) (bytes int64, err error) {
	r, err := m.historyRepository(ctx, profile)
	if err != nil {
		return 0, err
	}
	bytes, err = r.Usage(ctx)
	if err != nil {
		return
	}
	c, err := m.LoadConfig(ctx)
	if err != nil {
		return
	}
	remotes := map[model.RemoteID]model.ProfileID{}
	for _, r := range c.Remotes {
		remotes[r.ID] = r.ProfileID
	}
	for _, mount := range c.Mounts {
		if remotes[mount.RemoteID] != profile {
			continue
		}
		var pending int64
		var e error
		if local := m.localWorker(mount.ID); local != nil {
			local.mu.Lock()
			service := local.services
			local.mu.Unlock()
			if service != nil {
				pending, e = service.store.PendingHistoryBytes(ctx)
			}
		} else {
			e = m.withStore(ctx, mount.ID, "/history/pending-bytes", nil, &pending, func(ctx context.Context, s *store.Store) error {
				var e error
				pending, e = s.PendingHistoryBytes(ctx)
				return e
			})
		}
		if errors.Is(e, errNoState) {
			continue
		}
		if e != nil {
			return bytes, e
		}
		bytes += pending
	}
	return
}

// RunHistoryMaintenance also consumes outboxes of stopped/archived mappings.
// It does not mount anything or acquire cloud credentials.
func (m *Manager) RunHistoryMaintenance(ctx context.Context) {
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		m.retryRemovals(ctx)
		c, err := m.LoadConfig(ctx)
		if err == nil {
			for _, mount := range c.Mounts {
				if ctx.Err() != nil {
					return
				}
				var state model.MountStatus
				probe := m.call(ctx, mount.ID, "/status", nil, &state)
				if probe == nil {
					continue
				}
				if !os.IsNotExist(probe) {
					continue
				}
				batchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				_, _ = m.HistorySync(batchCtx, mount.ID)
				cancel()
			}
		}
		timer.Reset(30 * time.Second)
	}
}
