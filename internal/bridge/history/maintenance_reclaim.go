package history

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

const retirementRecordName = "retire-job.json"

type retirementRecord struct {
	Schema   int    `json:"schema"`
	ID       string `json:"id"`
	PlanHash string `json:"plan_sha256"`
	Isolated bool   `json:"isolated,omitempty"`
}

type retirementPlan struct {
	Profile  model.ProfileID `json:"profile"`
	Identity string          `json:"identity"`
	Epoch    retiredEpoch    `json:"epoch"`
	Head     string          `json:"head"`
	Versions []Version       `json:"versions"`
}

type retirementActive struct {
	Catalogue catalogue
	Head      string
	Versions  []Version
}

type RetirementSnapshot func(context.Context) (RetentionPolicy, func(), error)

func (r *Repository) retirementDir(rec retirementRecord) string {
	return filepath.Join(r.dir, "retirements", rec.ID)
}

func (r *Repository) readRetirement() (rec retirementRecord, plan retirementPlan, err error) {
	_, err = readMaintenanceJSON(filepath.Join(r.dir, retirementRecordName), 16<<10, &rec)
	if errors.Is(err, os.ErrNotExist) && rec.Schema == 0 {
		return rec, plan, nil
	}
	if err != nil {
		return rec, plan, err
	}
	if rec.Schema != 1 || !validUUID(rec.ID) || !validHash(rec.PlanHash) {
		return rec, plan, ErrIntegrity
	}
	raw, err := readMaintenanceJSON(filepath.Join(r.retirementDir(rec), "plan.json"), 128<<20, &plan)
	if err != nil {
		return rec, plan, err
	}
	if maintenanceJSONHash(raw) != rec.PlanHash || plan.Profile != r.profile || plan.Identity != r.identity ||
		!validEpoch(plan.Epoch.Git) || plan.Epoch.After.IsZero() || !validHistoryOID(plan.Head) {
		return rec, plan, ErrIntegrity
	}
	return rec, plan, nil
}

func (r *Repository) writeRetirement(rec retirementRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(r.dir, retirementRecordName), raw)
}

func (r *Repository) retirementActiveView(ctx context.Context) (view retirementActive, active *Repository, err error) {
	err = r.locked(ctx, func(ctx context.Context) error {
		var err error
		view.Catalogue, err = r.loadCatalogue()
		if err != nil {
			return err
		}
		view.Head, err = r.head(ctx)
		if err != nil {
			return err
		}
		active = cloneRepository(r)
		return nil
	})
	return
}

// ReclaimRetiredHistory processes at most one retired epoch. Retirement is
// decided with a fresh protection proof; only an isolated private directory
// is physically deleted after the account barrier is released.
func (r *Repository) ReclaimRetiredHistory(ctx context.Context, now time.Time, snapshot RetirementSnapshot) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	unlock, err := r.maintenanceLock(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	rec, plan, err := r.readRetirement()
	if err != nil {
		return 0, err
	}
	active, source, err := r.retirementActiveView(ctx)
	if err != nil {
		return 0, err
	}
	eligible := func(epoch retiredEpoch) bool {
		return !now.Before(epoch.After) && !slices.Contains(active.Catalogue.UpgradeBackups, epoch.Git)
	}
	if rec.ID == "" && !slices.ContainsFunc(active.Catalogue.Previous, eligible) {
		return 0, nil
	}
	if snapshot == nil || active.Head == "" {
		return 0, ErrIntegrity
	}
	cmd := source.gitCommand(ctx, nil, "fsck", "--no-reflogs", "--full", "--no-dangling")
	if err := cmd.Run(); err != nil {
		return 0, errors.Join(ErrIntegrity, ctx.Err(), err)
	}
	if err := r.locked(ctx, func(ctx context.Context) error {
		head, err := r.head(ctx)
		if err != nil || head != active.Head || r.gitDir != source.gitDir {
			return errors.Join(ErrMaintenanceChanged, err)
		}
		if err := r.syncIndex(ctx); err != nil {
			return err
		}
		active.Versions, err = r.allVersions(ctx)
		return err
	}); err != nil {
		return 0, err
	}
	if rec.ID != "" {
		done, err := r.isolateRetirement(ctx, now, active, rec, plan, true, snapshot)
		if err != nil || !done {
			return 0, err
		}
		rec.Isolated = true
		return r.removeIsolatedRetirement(ctx, rec)
	}
	for _, epoch := range active.Catalogue.Previous {
		if !eligible(epoch) {
			continue
		}
		rec, plan, err := r.prepareRetirement(ctx, source, epoch)
		if err != nil {
			return 0, err
		}
		done, isolationErr := r.isolateRetirement(ctx, now, active, rec, plan, false, snapshot)
		saved, _, readErr := r.readRetirement()
		if readErr != nil {
			return 0, errors.Join(isolationErr, readErr)
		}
		if saved.ID == "" {
			discardErr := discardRetirementMetadata(r.retirementDir(rec))
			if isolationErr != nil || discardErr != nil {
				return 0, errors.Join(isolationErr, discardErr)
			}
			continue
		}
		if saved.ID != rec.ID || !done || isolationErr != nil {
			return 0, errors.Join(ErrIntegrity, isolationErr)
		}
		return r.removeIsolatedRetirement(ctx, saved)
	}
	return 0, nil
}

func (r *Repository) prepareRetirement(ctx context.Context, source *Repository, epoch retiredEpoch) (retirementRecord, retirementPlan, error) {
	old := cloneRepository(source)
	old.gitDir = filepath.Join(r.dir, filepath.FromSlash(epoch.Git))
	if err := platform.CheckNoSymlinks(old.gitDir); err != nil {
		return retirementRecord{}, retirementPlan{}, err
	}
	head, err := old.head(ctx)
	if err != nil || !validHistoryOID(head) {
		return retirementRecord{}, retirementPlan{}, errors.Join(ErrIntegrity, err)
	}
	if err := old.syncIndex(ctx); err != nil {
		return retirementRecord{}, retirementPlan{}, err
	}
	versions, err := old.allVersions(ctx)
	if err != nil {
		return retirementRecord{}, retirementPlan{}, err
	}
	plan := retirementPlan{Profile: r.profile, Identity: r.identity, Epoch: epoch, Head: head, Versions: versions}
	raw, err := json.Marshal(plan)
	if err != nil || len(raw) > 128<<20 {
		return retirementRecord{}, retirementPlan{}, errors.Join(ErrLimit, err)
	}
	rec := retirementRecord{Schema: 1, ID: uuid.NewString(), PlanHash: maintenanceJSONHash(raw)}
	dir := r.retirementDir(rec)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return retirementRecord{}, retirementPlan{}, err
	}
	if err := platform.SyncDir(filepath.Dir(dir)); err != nil {
		return retirementRecord{}, retirementPlan{}, err
	}
	err = writePrivate(filepath.Join(dir, "plan.json"), raw)
	return rec, plan, err
}

func (r *Repository) isolateRetirement(ctx context.Context, now time.Time, active retirementActive, rec retirementRecord, plan retirementPlan, known bool, snapshot RetirementSnapshot) (bool, error) {
	owned, releaseAccount, err := platform.AdmitHistoryProtection(ctx, r.protectionDomain, r.identity, false)
	if err != nil {
		return false, err
	}
	defer releaseAccount()
	policy, releaseSnapshot, err := snapshot(owned)
	if releaseSnapshot != nil {
		defer releaseSnapshot()
	}
	if err != nil {
		return false, err
	}
	policy, _, err = normalizeMaintenancePolicy(policy)
	if err != nil {
		return false, err
	}
	isolated := false
	err = r.locked(owned, func(ctx context.Context) error {
		current, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		head, err := r.head(ctx)
		if err != nil || current.Active != active.Catalogue.Active || head != active.Head {
			return errors.Join(ErrMaintenanceChanged, err)
		}
		if current.Schema != 2 || current.Active == plan.Epoch.Git || slices.Contains(current.UpgradeBackups, plan.Epoch.Git) {
			return ErrIntegrity
		}
		if now.Before(plan.Epoch.After) {
			return nil
		}
		previous := slices.IndexFunc(current.Previous, func(v retiredEpoch) bool { return v.Git == plan.Epoch.Git })
		if previous < 0 && !known || previous >= 0 && (!current.Previous[previous].After.Equal(plan.Epoch.After) || rec.Isolated) {
			return ErrIntegrity
		}
		keep, err := r.retirementHasProtectedContent(ctx, active.Versions, plan.Versions, policy)
		if err != nil || keep {
			return err
		}
		if rec.Isolated {
			isolated, err = r.retirementOriginalAbsent(plan)
			return err
		}
		if err := r.checkRetirementGit(ctx, rec, plan, previous >= 0); err != nil {
			return err
		}
		if !known {
			if err := r.writeRetirement(rec); err != nil {
				return err
			}
		}
		if previous >= 0 {
			current.Previous = slices.Delete(current.Previous, previous, previous+1)
			raw, err := json.Marshal(current)
			if err != nil {
				return err
			}
			if err := writePrivate(filepath.Join(r.dir, "active.json"), raw); err != nil {
				return err
			}
		}
		if err := r.moveRetirementFiles(rec, plan); err != nil {
			return err
		}
		rec.Isolated = true
		if err := r.writeRetirement(rec); err != nil {
			return err
		}
		isolated = true
		return nil
	})
	return isolated, err
}

func (r *Repository) retirementHasProtectedContent(ctx context.Context, active, old []Version, policy RetentionPolicy) (bool, error) {
	leases, err := r.activeLeases(old)
	if err != nil || len(leases) > 0 {
		return len(leases) > 0, err
	}
	pins, err := r.readPins()
	if err != nil {
		return false, err
	}
	combined := slices.Clone(active)
	byID := make(map[string]Version, len(active))
	for _, v := range active {
		byID[v.ID] = v
	}
	for _, v := range old {
		if retained, ok := byID[v.ID]; ok {
			if !maintenanceVersionEqual(retained, v) {
				return false, ErrIntegrity
			}
		} else {
			combined = append(combined, v)
		}
	}
	slices.SortFunc(combined, func(a, b Version) int {
		if a.Order < b.Order {
			return -1
		}
		if a.Order > b.Order {
			return 1
		}
		return 0
	})
	for _, v := range retainVersions(combined, policy, pins, nil) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if _, ok := byID[v.ID]; !ok {
			return true, nil
		}
	}
	return false, nil
}

func retirementPathExists(path string, directory bool) (bool, error) {
	if err := platform.CheckNoSymlinks(path); err != nil {
		return false, err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
		return false, ErrIntegrity
	}
	return true, nil
}

func (r *Repository) checkRetirementGit(ctx context.Context, rec retirementRecord, plan retirementPlan, listed bool) error {
	original := filepath.Join(r.dir, filepath.FromSlash(plan.Epoch.Git))
	isolated := filepath.Join(r.retirementDir(rec), "history.git")
	atOriginal, err := retirementPathExists(original, true)
	if err != nil {
		return err
	}
	atIsolated, err := retirementPathExists(isolated, true)
	if err != nil || atOriginal == atIsolated || listed && !atOriginal {
		return errors.Join(ErrIntegrity, err)
	}
	repo := cloneRepository(r)
	repo.gitDir = original
	if atIsolated {
		repo.gitDir = isolated
	}
	head, err := repo.head(ctx)
	if err != nil || head != plan.Head {
		return errors.Join(ErrIntegrity, err)
	}
	return nil
}

func (r *Repository) moveRetirementFiles(rec retirementRecord, plan retirementPlan) error {
	original := filepath.Join(r.dir, filepath.FromSlash(plan.Epoch.Git))
	dir := r.retirementDir(rec)
	pairs := []struct {
		from, to  string
		directory bool
	}{{original, filepath.Join(dir, "history.git"), true},
		{filepath.Join(filepath.Dir(original), "index.db"), filepath.Join(dir, "index.db"), false}}
	for _, pair := range pairs {
		from, err := retirementPathExists(pair.from, pair.directory)
		if err != nil {
			return err
		}
		to, err := retirementPathExists(pair.to, pair.directory)
		if err != nil || from && to || pair.directory && !from && !to {
			return errors.Join(ErrIntegrity, err)
		}
		if from {
			if err := os.Rename(pair.from, pair.to); err != nil {
				return err
			}
		}
	}
	return errors.Join(platform.SyncDir(filepath.Dir(original)), platform.SyncDir(dir))
}

func (r *Repository) retirementOriginalAbsent(plan retirementPlan) (bool, error) {
	original := filepath.Join(r.dir, filepath.FromSlash(plan.Epoch.Git))
	exists, err := retirementPathExists(original, true)
	if err != nil || exists {
		return false, errors.Join(ErrIntegrity, err)
	}
	return true, nil
}

func (r *Repository) removeIsolatedRetirement(ctx context.Context, rec retirementRecord) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !rec.Isolated {
		return 0, ErrIntegrity
	}
	dir := r.retirementDir(rec)
	git := filepath.Join(dir, "history.git")
	index := filepath.Join(dir, "index.db")
	if _, err := retirementPathExists(git, true); err != nil {
		return 0, err
	}
	if _, err := retirementPathExists(index, false); err != nil {
		return 0, err
	}
	if err := os.RemoveAll(git); err != nil {
		return 0, err
	}
	if err := os.Remove(index); err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	if err := platform.SyncDir(dir); err != nil {
		return 0, err
	}
	if err := os.Remove(filepath.Join(r.dir, retirementRecordName)); err != nil {
		return 0, err
	}
	if err := platform.SyncDir(r.dir); err != nil {
		return 0, err
	}
	return 1, discardRetirementMetadata(dir)
}

func discardRetirementMetadata(dir string) error {
	if err := os.Remove(filepath.Join(dir, "plan.json")); err != nil {
		return err
	}
	if err := os.Remove(dir); err != nil {
		return err
	}
	return platform.SyncDir(filepath.Dir(dir))
}
