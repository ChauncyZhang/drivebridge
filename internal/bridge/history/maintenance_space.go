package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/diskusage"
)

var (
	ErrMaintenanceLowSpace        = errors.New("history_low_space")
	ErrMaintenanceProtectedBudget = errors.New("over_budget_protected")
)

type MaintenanceSpaceError struct {
	Cause   error
	Storage model.HistoryMaintenanceStorage
}

func (e *MaintenanceSpaceError) Error() string {
	if errors.Is(e.Cause, ErrMaintenanceProtectedBudget) {
		return fmt.Sprintf("%v: protected %d bytes, budget %d bytes", e.Cause, e.Storage.ProtectedBytes, e.Storage.BudgetBytes)
	}
	return fmt.Sprintf("%v: requires %d free bytes, %d available", e.Cause, e.Storage.RequiredFreeBytes, e.Storage.AvailableBytes)
}

func (e *MaintenanceSpaceError) Unwrap() error { return e.Cause }

func (r *Repository) maintenanceAvailable(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if r.availableSpace != nil {
		return r.availableSpace(r.dir)
	}
	info, err := diskusage.New(r.dir)
	return info.Available, err
}

func addMaintenanceBytes(parts ...uint64) (uint64, error) {
	var size uint64
	for _, n := range parts {
		if n > math.MaxUint64-size {
			return 0, ErrLimit
		}
		size += n
	}
	return size, nil
}

// Logical content counts an exact SHA and size once, irrespective of entry,
// version, document role, or whether older data also uses a shared asset.
func logicalMaintenanceBytes(ctx context.Context, versions []Version) (uint64, error) {
	seen := map[string]int64{}
	var size uint64
	for _, v := range versions {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		for _, ref := range maintenanceVersionRefs(v) {
			if ref.Size < 0 || !validHash(ref.SHA256) {
				return 0, ErrIntegrity
			}
			if previous, ok := seen[ref.SHA256]; ok {
				if previous != ref.Size {
					return 0, ErrIntegrity
				}
				continue
			}
			seen[ref.SHA256] = ref.Size
			var err error
			size, err = addMaintenanceBytes(size, uint64(ref.Size))
			if err != nil {
				return 0, err
			}
		}
	}
	return size, nil
}

func estimateMaintenanceCandidate(ctx context.Context, versions []Version, reusable map[string]Ref) (uint64, uint64, error) {
	// Estimate an uncompressible candidate and allow repeated tree/index
	// metadata and loose-object block overhead. Subsequent writes recheck
	// current free space, since this does not reserve blocks on the volume.
	estimate := uint64(4 << 20)
	var spool uint64
	seen := map[string]Ref{}
	for _, v := range versions {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return 0, 0, err
		}
		estimate, err = addMaintenanceBytes(estimate, 64<<10, uint64(len(raw))*8)
		if err != nil {
			return 0, 0, err
		}
		for _, ref := range maintenanceVersionRefs(v) {
			if ref.OID == "" || reusable[ref.OID] == ref {
				continue
			}
			if ref.Size < 0 || !validHistoryOID(ref.OID) {
				return 0, 0, ErrIntegrity
			}
			if prior, ok := seen[ref.OID]; ok {
				if prior != ref {
					return 0, 0, ErrIntegrity
				}
				continue
			}
			seen[ref.OID] = ref
			size := uint64(ref.Size)
			estimate, err = addMaintenanceBytes(estimate, size, size/500, 8<<10)
			if err != nil {
				return 0, 0, err
			}
			spool = max(spool, size)
		}
	}
	return estimate, spool, nil
}

func maintenanceFileBytes(ctx context.Context, path string) (uint64, error) {
	if err := platform.CheckNoSymlinks(path); err != nil {
		return 0, err
	}
	var size uint64
	err := filepath.WalkDir(path, func(_ string, file os.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if file.IsDir() {
			return nil
		}
		info, err := file.Info()
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() < 0 {
			return ErrIntegrity
		}
		size, err = addMaintenanceBytes(size, uint64(info.Size()))
		return err
	})
	return size, err
}

func (r *Repository) epochMaintenanceFileBytes(ctx context.Context, epoch string) (uint64, error) {
	if !validEpoch(epoch) {
		return 0, ErrIntegrity
	}
	git := filepath.Join(r.dir, filepath.FromSlash(epoch))
	data, err := maintenanceFileBytes(ctx, git)
	if err != nil {
		return 0, err
	}
	index, err := maintenanceFileBytes(ctx, filepath.Join(filepath.Dir(git), "index.db"))
	if err != nil {
		return 0, err
	}
	return addMaintenanceBytes(data, index)
}

func (r *Repository) measureMaintenancePlan(ctx context.Context, current catalogue, all, protected []Version, policy RetentionPolicy, build bool) (model.HistoryMaintenanceStorage, error) {
	report := model.HistoryMaintenanceStorage{BudgetBytes: uint64(policy.MaxBytes), ReserveBytes: store.MinimumFreeBytes}
	var err error
	report.LogicalBytes, err = logicalMaintenanceBytes(ctx, all)
	if err != nil {
		return report, err
	}
	report.ProtectedBytes, err = logicalMaintenanceBytes(ctx, protected)
	if err != nil {
		return report, err
	}
	report.RepositoryBytes, err = maintenanceFileBytes(ctx, r.dir)
	if err != nil {
		return report, err
	}
	report.ActiveBytes, err = r.epochMaintenanceFileBytes(ctx, current.Active)
	if err != nil {
		return report, err
	}
	for _, previous := range current.Previous {
		size, err := r.epochMaintenanceFileBytes(ctx, previous.Git)
		if err != nil {
			return report, err
		}
		report.RetiredBytes, err = addMaintenanceBytes(report.RetiredBytes, size)
		if err != nil {
			return report, err
		}
	}
	if build {
		report.CandidateEstimate, report.SpoolEstimate, err = estimateMaintenanceCandidate(ctx, protected, nil)
		if err != nil {
			return report, err
		}
		report.RequiredFreeBytes, err = addMaintenanceBytes(report.CandidateEstimate, report.SpoolEstimate, report.ReserveBytes)
		if err != nil {
			return report, err
		}
	}
	report.PeakEstimate, err = addMaintenanceBytes(report.RepositoryBytes, report.CandidateEstimate, report.SpoolEstimate)
	if err != nil {
		return report, err
	}
	report.AvailableBytes, err = r.maintenanceAvailable(ctx)
	if err != nil {
		return report, err
	}
	if report.ProtectedBytes > report.BudgetBytes {
		return report, &MaintenanceSpaceError{Cause: ErrMaintenanceProtectedBudget, Storage: report}
	}
	if build && report.AvailableBytes < report.RequiredFreeBytes {
		return report, &MaintenanceSpaceError{Cause: ErrMaintenanceLowSpace, Storage: report}
	}
	return report, nil
}

func (r *Repository) checkMaintenanceWriteSpace(ctx context.Context, report model.HistoryMaintenanceStorage, extra uint64) error {
	available, err := r.maintenanceAvailable(ctx)
	if err != nil {
		return err
	}
	need, err := addMaintenanceBytes(store.MinimumFreeBytes, extra)
	if err != nil {
		return err
	}
	if available < need {
		report.AvailableBytes, report.RequiredFreeBytes, report.ReserveBytes = available, need, store.MinimumFreeBytes
		return &MaintenanceSpaceError{Cause: ErrMaintenanceLowSpace, Storage: report}
	}
	return nil
}

func (r *Repository) checkMaintenanceBatchSpace(ctx context.Context, record maintenanceRecord, budget MaintenanceBudget) error {
	n := uint64(budget.MaxBytes)
	versions := uint64(budget.MaxVersions)
	if versions > math.MaxUint64/(64<<10) {
		return ErrLimit
	}
	extra, err := addMaintenanceBytes(n, n, versions*(64<<10))
	if err != nil {
		return err
	}
	return r.checkMaintenanceWriteSpace(ctx, record.Job.Storage, extra)
}
