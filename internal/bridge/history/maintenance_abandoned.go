package history

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

const abandonedCertificate = "abandoned-job.json"
const abandonedJournal = "abandoned-maintenance-job.json"
const isolatedCandidatesDir = "abandoned-candidates"

type abandonedCleanup struct {
	Schema          int             `json:"schema"`
	ID              string          `json:"id"`
	Profile         model.ProfileID `json:"profile"`
	Identity        string          `json:"identity"`
	CertificateHash string          `json:"certificate_sha256"`
	Isolated        bool            `json:"isolated,omitempty"`
}

func (r *Repository) abandonedCatalogueRefs(ctx context.Context) (refs map[string]bool, err error) {
	err = r.locked(ctx, func(context.Context) error {
		var current maintenanceRecord
		_, err := readMaintenanceJSON(filepath.Join(r.dir, maintenanceRecordName), 16<<10, &current)
		if err != nil && (!errors.Is(err, os.ErrNotExist) || current.Schema != 0) {
			return err
		}
		if err == nil && (current.Schema != 1 || !validUUID(current.Job.ID) ||
			current.Job.CandidateEpoch != "epochs/"+current.Job.ID+"/history.git") {
			return ErrIntegrity
		}
		cat, err := r.loadCatalogue()
		if err != nil || cat.Schema != 2 {
			return errors.Join(ErrIntegrity, err)
		}
		refs = map[string]bool{cat.Active: true}
		if current.Schema != 0 {
			refs[current.Job.CandidateEpoch] = true
		}
		for _, old := range cat.Previous {
			refs[old.Git] = true
		}
		for _, backup := range cat.UpgradeBackups {
			refs[backup] = true
		}
		return nil
	})
	return
}

func (r *Repository) abandonedRecord(dir, id string) (record abandonedCleanup, err error) {
	name := filepath.Join(dir, abandonedCertificate)
	raw, err := readMaintenanceJSON(name, 16<<10, &maintenanceRecord{})
	if err != nil {
		return record, err
	}
	checked, _, err := r.readMaintenanceAt(name, dir)
	if err != nil || checked.Job.ID != id {
		return record, errors.Join(ErrIntegrity, err)
	}
	return abandonedCleanup{Schema: 1, ID: id, Profile: r.profile, Identity: r.identity,
		CertificateHash: maintenanceJSONHash(raw)}, nil
}

func (r *Repository) findAbandonedMaintenance(ctx context.Context, refs map[string]bool) (abandonedCleanup, error) {
	var none abandonedCleanup
	dir := filepath.Join(r.dir, "epochs")
	if err := platform.CheckNoSymlinks(dir); err != nil {
		return none, err
	}
	epochs, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	for _, entry := range epochs {
		if err := ctx.Err(); err != nil {
			return none, err
		}
		id := entry.Name()
		if !entry.IsDir() || !validUUID(id) || refs["epochs/"+id+"/history.git"] {
			continue
		}
		rec, err := r.abandonedRecord(filepath.Join(dir, id), id)
		if errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrIntegrity) {
			continue
		}
		return rec, err
	}
	return none, nil
}

// ReclaimAbandonedMaintenance removes one disconnected, certified candidate.
// The external cleanup record survives a crash halfway through removing the
// isolated directory. The original epoch and its catalogue are never changed.
func (r *Repository) ReclaimAbandonedMaintenance(ctx context.Context) (int, error) {
	unlock, err := r.maintenanceLock(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	journal := filepath.Join(r.dir, abandonedJournal)
	var rec abandonedCleanup
	_, err = readMaintenanceJSON(journal, 16<<10, &rec)
	newRecord := errors.Is(err, os.ErrNotExist) && rec.Schema == 0
	if err != nil && !newRecord {
		return 0, err
	}
	refs, err := r.abandonedCatalogueRefs(ctx)
	if err != nil {
		return 0, err
	}
	if newRecord {
		rec, err = r.findAbandonedMaintenance(ctx, refs)
		if err != nil || rec.ID == "" {
			return 0, err
		}
	}
	if rec.Schema != 1 || !validUUID(rec.ID) || !validHash(rec.CertificateHash) ||
		rec.Profile != r.profile || rec.Identity != r.identity || refs["epochs/"+rec.ID+"/history.git"] {
		return 0, ErrIntegrity
	}

	original := filepath.Join(r.dir, "epochs", rec.ID)
	isolationRoot := filepath.Join(r.dir, isolatedCandidatesDir)
	isolated := filepath.Join(isolationRoot, rec.ID)
	sourceExists, err := retirementPathExists(original, true)
	if err != nil {
		return 0, err
	}
	targetExists, err := retirementPathExists(isolated, true)
	if err != nil || sourceExists && targetExists || newRecord && (!sourceExists || targetExists) {
		return 0, errors.Join(ErrIntegrity, err)
	}
	if sourceExists && rec.Isolated || !sourceExists && !targetExists && !rec.Isolated {
		return 0, ErrIntegrity
	}
	if sourceExists {
		checked, err := r.abandonedRecord(original, rec.ID)
		if err != nil || checked != rec {
			return 0, errors.Join(ErrIntegrity, err)
		}
		if err := platform.EnsurePrivateDir(isolationRoot); err != nil {
			return 0, err
		}
		if newRecord {
			if err := writeAbandonedCleanup(journal, rec); err != nil {
				return 0, err
			}
		}
		if err := os.Rename(original, isolated); err != nil {
			return 0, err
		}
		targetExists = true
	}
	if targetExists && !rec.Isolated {
		checked, err := r.abandonedRecord(isolated, rec.ID)
		if err != nil || checked != rec {
			return 0, errors.Join(ErrIntegrity, err)
		}
		if err := errors.Join(platform.SyncDir(filepath.Dir(original)), platform.SyncDir(isolationRoot)); err != nil {
			return 0, err
		}
		rec.Isolated = true
		if err := writeAbandonedCleanup(journal, rec); err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if targetExists {
		if err := os.RemoveAll(isolated); err != nil {
			return 0, err
		}
		if err := platform.SyncDir(isolationRoot); err != nil {
			return 0, err
		}
	}
	if err := os.Remove(journal); err != nil {
		return 0, err
	}
	if err := platform.SyncDir(r.dir); err != nil {
		return 0, err
	}
	return 1, nil
}

func writeAbandonedCleanup(name string, rec abandonedCleanup) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writePrivate(name, raw)
}
