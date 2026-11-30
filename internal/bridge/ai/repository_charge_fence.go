package ai

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const chargeRepositoryFloor = "5"
const repositoryChargeFenceKey = "protection_charge_fence"

// The quota fence binds the original source to its installation without
// rewriting the original scope or membership history.
type repositoryChargeFence struct {
	SchemaVersion int               `json:"schema_version"`
	Installation  string            `json:"installation"`
	Source        string            `json:"source"`
	BaseFloor     string            `json:"base_floor"`
	Original      repositoryUpgrade `json:"original"`
}

func isProtectedRepositoryFloor(floor string) bool {
	return floor == "3" || floor == "4" || floor == chargeRepositoryFloor
}

func readRepositoryChargeFence(tx *bolt.Tx) (*repositoryChargeFence, error) {
	meta := tx.Bucket([]byte("meta"))
	if meta == nil {
		return nil, ErrEvidenceIntegrity
	}
	raw := meta.Get([]byte(repositoryChargeFenceKey))
	if string(meta.Get([]byte("schema_version"))) != chargeRepositoryFloor {
		if raw != nil {
			return nil, ErrEvidenceIntegrity
		}
		return nil, nil
	}
	if tx.Bucket([]byte(originalEntryAliasesBucket)) == nil || tx.Bucket([]byte(nativeTaskAdmissionBucket)) == nil {
		return nil, ErrEvidenceIntegrity
	}
	var fence repositoryChargeFence
	if json.Unmarshal(raw, &fence) != nil || fence.SchemaVersion != 1 || !repositoryUUID(fence.Source) ||
		!repositoryUUID(fence.Installation) || fence.BaseFloor != "3" && fence.BaseFloor != "4" ||
		fence.Source != string(meta.Get([]byte("protection_source"))) || fence.Original.Source != fence.Source {
		return nil, ErrEvidenceIntegrity
	}
	return &fence, nil
}

func (r *Repository) prepareChargeFence(ctx context.Context, version string, o RepositoryOptions) error {
	p := r.protection
	if o.ChargeInstallation == "" {
		return nil
	}
	if p.chargeFence != nil {
		p.chargeFence.BaseFloor = p.floor
		return verifyRepositoryChargeFence(ctx, r.dir, p.scope, p.upgrade, p.chargeFence)
	}
	fence := repositoryChargeFence{SchemaVersion: 1, Installation: o.ChargeInstallation,
		Source: p.source, BaseFloor: p.floor, Original: p.upgrade}
	if isProtectedRepositoryFloor(version) {
		if r.expectedBootstrap == nil {
			return model.ErrVersionChanged
		}
		// For an existing protected root, independently retain its last
		// original revision, including tasks, attempts and original artifacts.
		fence.Original = repositoryUpgrade{SchemaVersion: 1, Source: p.source, BeforeSchema: version,
			BeforeRevision: r.expectedBootstrap.Revision, ScopeHash: hashJSON(p.scope), At: time.Now().UTC(), ObservationSHA256: r.observationHash()}
		copyProtection := *p
		copyProtection.upgrade = fence.Original
		reader := &Repository{db: r.db, dir: r.dir, protection: &copyProtection, fileIdentity: r.fileIdentity,
			fileInfo: r.fileInfo, expectedBootstrap: r.expectedBootstrap}
		var err error
		fence.Original.Manifest, fence.Original.ManifestSHA256, err = reader.backupProtection(ctx, o.SpacePolicy)
		if err != nil {
			return err
		}
	}
	if err := verifyRepositoryChargeFence(ctx, r.dir, p.scope, p.upgrade, &fence); err != nil {
		return err
	}
	p.chargeFence = &fence
	return nil
}

func verifyRepositoryChargeFence(ctx context.Context, dir string, scope RepositoryScope, genesis repositoryUpgrade, fence *repositoryChargeFence) error {
	if fence == nil || fence.Original == genesis {
		return ctx.Err()
	}
	if fence.Original.OriginalAbsent || fence.Original.ObservationSHA256 == "" ||
		fence.Original.BeforeSchema != "3" && fence.Original.BeforeSchema != "4" {
		return ErrEvidenceIntegrity
	}
	return verifyRepositorySnapshot(ctx, dir, scope, fence.Original, true)
}

const nativeTaskAdmissionBucket = "native_task_admission"

type nativeTaskOrigin string

const (
	nativeTaskCreated   nativeTaskOrigin = "native_creation"
	originalTaskAdopted nativeTaskOrigin = "original_adoption"
)

// Record provenance in the same transaction as the task or original adoption.
func (r *Repository) nativeTaskAdmissionDigest(id string, origin nativeTaskOrigin) string {
	fence := r.protection.chargeFence
	return hashJSON([]string{fence.Installation, fence.Source, id, string(origin)})
}

func (r *Repository) recordNativeTaskCreationTx(tx *bolt.Tx, task Task) error {
	return r.recordNativeTaskOriginTx(tx, task.ID, nativeTaskCreated)
}

func (r *Repository) recordNativeTaskOriginTx(tx *bolt.Tx, id string, origin nativeTaskOrigin) error {
	if r.protection == nil || r.protection.chargeFence == nil {
		return nil
	}
	admission := tx.Bucket([]byte(nativeTaskAdmissionBucket))
	if admission == nil || admission.Get([]byte(id)) != nil {
		return ErrEvidenceIntegrity
	}
	return admission.Put([]byte(id), []byte(r.nativeTaskAdmissionDigest(id, origin)))
}

func (r *Repository) nativeTaskOriginTx(tx *bolt.Tx, id string) (nativeTaskOrigin, error) {
	if r.protection == nil || r.protection.chargeFence == nil {
		return "", nil
	}
	admission := tx.Bucket([]byte(nativeTaskAdmissionBucket))
	if admission == nil {
		return "", ErrEvidenceIntegrity
	}
	raw := admission.Get([]byte(id))
	if raw == nil {
		return "", nil
	}
	switch string(raw) {
	case r.nativeTaskAdmissionDigest(id, nativeTaskCreated):
		return nativeTaskCreated, nil
	case r.nativeTaskAdmissionDigest(id, originalTaskAdopted):
		return originalTaskAdopted, nil
	default:
		return "", ErrEvidenceIntegrity
	}
}

func (r *Repository) nativeTaskAdmittedTx(tx *bolt.Tx, task Task) (bool, error) {
	if r.protection == nil || r.protection.chargeFence == nil {
		return true, nil
	}
	origin, err := r.nativeTaskOriginTx(tx, task.ID)
	return origin != "", err
}
