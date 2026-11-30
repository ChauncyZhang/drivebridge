package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

var ErrHistoryProtectionRequired = errors.New("store requires history protection protocol")

func protectedStoreSchema(version string) bool { return version == "6" || version == "7" }

func protectionReaderFloor(record protectionUpgradeRecord) int {
	// Older protected6 writers rewrite their upgrade struct and would erase
	// quarantine evidence. Only these incomplete sources require the new floor.
	if record.LegacyAIReferencesSHA256 != "" {
		return 7
	}
	return 6
}

type storeProtection struct {
	domain   string
	scope    Scope
	instance string
	source   string
	upgrade  protectionUpgradeRecord
}
type protectionUpgradeRecord struct {
	LegacyAIReferencesSHA256 string    `json:"legacy_ai_references_sha256,omitempty"`
	SchemaVersion            int       `json:"schema_version"`
	BeforeSchema             int       `json:"before_schema"`
	BeforeRevision           uint64    `json:"before_revision"`
	ScopeHash                string    `json:"scope_hash"`
	OriginalAbsent           bool      `json:"original_absent"`
	Manifest                 string    `json:"manifest,omitempty"`
	ManifestSHA256           string    `json:"manifest_sha256,omitempty"`
	At                       time.Time `json:"at"`
}

func protectionScopeHash(scope Scope) string {
	raw, _ := json.Marshal(scope)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
func validScope(scope Scope) bool {
	return canonicalUUID(string(scope.MountID)) && canonicalUUID(string(scope.ProfileID)) && canonicalUUID(string(scope.RemoteID)) && scope.IdentityHash != "" && scope.FolderToken != ""
}

// OpenProtected acquires account admission before mount/database ownership,
// validates the complete scope before migrations, and seals a self-contained
// pre-upgrade backup before committing reader floor6 (floor7 for incomplete old
// AI references). The returned Store is bound.
// Callers holding entry/path/policy locks must admit outside those locks first.
func OpenProtected(ctx context.Context, dir string, scope Scope, domain string, o Options) (*Store, error) {
	if !validScope(scope) || !filepath.IsAbs(dir) {
		return nil, model.ErrIdentityChanged
	}
	if o.ExpectedHistorySource != "" && !canonicalUUID(o.ExpectedHistorySource) {
		return nil, ErrInvalidState
	}
	ctx, release, err := platform.AdmitHistoryProtection(ctx, domain, scope.IdentityHash, true)
	if err != nil {
		return nil, err
	}
	defer release()
	return openWithContext(ctx, filepath.Clean(dir), o, &storeProtection{domain: domain, scope: scope, instance: uuid.NewString(), source: o.ExpectedHistorySource})
}

// AdmitHistoryReferences must precede the caller's entry/path/policy locks. Store
// transactions also call it before s.mu; an inherited account owner is reused.
// Legacy Stores cannot produce a protocol snapshot and retain their old API.
func (s *Store) AdmitHistoryReferences(ctx context.Context) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if s.protection == nil {
		return ctx, func() {}, nil
	}
	return platform.AdmitHistoryProtection(ctx, s.protection.domain, s.protection.scope.IdentityHash, true)
}

func validateProtectionScopeTx(tx *bolt.Tx, scope Scope) error {
	meta := tx.Bucket([]byte("meta"))
	if meta == nil {
		return tx.ForEach(func([]byte, *bolt.Bucket) error { return ErrIntegrity })
	}
	var old Scope
	err := get(tx, "meta", "scope", &old)
	if err == nil {
		if old != scope {
			return model.ErrIdentityChanged
		}
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	// An unbound database may only represent uninitialized content. Do not adopt
	// existing unscoped work into a caller's account.
	for _, name := range []string{"entries", "jobs", "conflicts", "namespace", "recovery", "createops", "snapshots", "history_events", "ai_receipts", "ai_validations", "ai_pins"} {
		if b := tx.Bucket([]byte(name)); b != nil {
			k, _ := b.Cursor().First()
			if k != nil {
				return model.ErrIdentityChanged
			}
		}
	}
	return nil
}

// prepareProtectionUpgrade runs with exclusive worker.lock ownership, before any
// initialization, recovery or index write. A failed attempt leaves original DB
// transactions unchanged; a fully written orphan backup is never overwritten.
func prepareProtectionUpgrade(ctx context.Context, s *Store, existed bool) (record protectionUpgradeRecord, err error) {
	currentSchema := 0
	err = s.db.View(func(tx *bolt.Tx) error {
		if s.protection.source != "" {
			meta := tx.Bucket([]byte("meta"))
			if meta == nil || string(meta.Get([]byte("history_source"))) != s.protection.source {
				return model.ErrVersionChanged
			}
		}
		if err := validateProtectionScopeTx(tx, s.protection.scope); err != nil {
			return err
		}
		record = protectionUpgradeRecord{SchemaVersion: 1, BeforeRevision: uint64(tx.ID()), ScopeHash: protectionScopeHash(s.protection.scope), OriginalAbsent: !existed, At: time.Now().UTC()}
		if m := tx.Bucket([]byte("meta")); m != nil {
			currentSchema, err = strconv.Atoi(string(m.Get([]byte("schema_version"))))
			if err != nil || currentSchema < 1 || currentSchema > 7 {
				return ErrIntegrity
			}
			if currentSchema >= 6 {
				if err := get(tx, "meta", "history_protection_upgrade", &record); err != nil {
					return err
				}
				if currentSchema != protectionReaderFloor(record) {
					return ErrIntegrity
				}
				return nil
			}
			// Both fields commit with floor6 in the same original transaction. Their
			// presence with an older floor is corruption/downgrade evidence, not an
			// invitation to replace the committed baseline.
			if m.Get([]byte("history_protection_upgrade")) != nil || m.Get([]byte("history_protection_instance")) != nil {
				return ErrIntegrity
			}
			record.BeforeSchema = currentSchema
			refs, e := legacyAIReferenceAuditTx(ctx, tx, s.dir)
			if e != nil {
				return e
			}
			record.LegacyAIReferencesSHA256 = legacyAIReferencesHash(refs)
		}
		return nil
	})
	if err != nil {
		return record, err
	}
	if currentSchema < 6 && existed {
		destination := filepath.Join(s.dir, "upgrades", "protection-"+uuid.NewString())
		if _, err = s.BackupAIUpgrade(ctx, destination); err != nil {
			return record, err
		}
		rel, e := filepath.Rel(s.dir, filepath.Join(destination, "manifest.json"))
		if e != nil {
			return record, e
		}
		raw, e := os.ReadFile(filepath.Join(destination, "manifest.json"))
		if e != nil {
			return record, e
		}
		h := sha256.Sum256(raw)
		record.Manifest = filepath.ToSlash(rel)
		record.ManifestSHA256 = hex.EncodeToString(h[:])
	}
	if err = verifyProtectionUpgrade(ctx, s.dir, s.protection.scope, record); err != nil {
		return record, err
	}
	return record, nil
}

func (s *Store) HistoryProtectionSnapshot(ctx context.Context, req model.HistoryProtectionRequest) (out model.HistoryProtectionSnapshot, err error) {
	if err = ctx.Err(); err != nil {
		return out, err
	}
	if s.protection == nil {
		return out, ErrHistoryProtectionRequired
	}
	p := s.protection
	if req.ProfileID != p.scope.ProfileID || req.MountID != p.scope.MountID || req.IdentityHash != p.scope.IdentityHash || req.Root != s.dir || req.ScopeHash != protectionScopeHash(p.scope) {
		return out, model.ErrIdentityChanged
	}
	if !canonicalUUID(req.Fence) {
		return out, ErrInvalidState
	}
	// No writer admission, backup, index rebuild or scope recovery on this path.
	// Revision and references are read from the SAME original transaction.
	err = s.view(ctx, func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		instance := p.instance
		if req.ExpectedInstance != "" && req.ExpectedInstance != instance {
			return model.ErrVersionChanged
		}
		for _, bucket := range buckets {
			if tx.Bucket([]byte(bucket)) == nil {
				return ErrIntegrity
			}
		}
		var protected model.HistoryProtection
		var e error
		schema := 1
		if p.upgrade.LegacyAIReferencesSHA256 != "" {
			// Schema2 is an incomplete source binding, never a maintenance proof.
			// Existing schema1 coordinators explicitly reject this envelope.
			if e = auditSealedLegacyAIReferencesTx(ctx, tx, s.dir, p.upgrade); e == nil {
				protected.Source = string(tx.Bucket([]byte("meta")).Get([]byte("history_source")))
				schema = 2
			}
		} else {
			protected, e = historyProtectionTx(ctx, tx)
		}
		if e != nil {
			return e
		}
		if !canonicalUUID(protected.Source) {
			return ErrIntegrity
		}
		if req.ExpectedSource != "" && req.ExpectedSource != protected.Source {
			return model.ErrVersionChanged
		}
		out = model.HistoryProtectionSnapshot{SchemaVersion: schema, ProfileID: p.scope.ProfileID, MountID: p.scope.MountID, IdentityHash: p.scope.IdentityHash, Root: s.dir, ScopeHash: req.ScopeHash, Instance: instance, Revision: uint64(tx.ID()), Fence: req.Fence, Protection: protected}
		return ctx.Err()
	})
	return
}

// Check the immutable protocol seal before any protected database mutation.
// This check is transaction-local and never re-enters account admission.
func (s *Store) checkProtectionTx(tx *bolt.Tx) error {
	p := s.protection
	if p == nil {
		return nil
	}
	m := tx.Bucket([]byte("meta"))
	if m == nil || string(m.Get([]byte("schema_version"))) != strconv.Itoa(protectionReaderFloor(p.upgrade)) {
		return ErrIntegrity
	}
	if p.source != "" && string(m.Get([]byte("history_source"))) != p.source {
		return model.ErrVersionChanged
	}
	if err := validateProtectionScopeTx(tx, p.scope); err != nil {
		return err
	}
	var record protectionUpgradeRecord
	if err := get(tx, "meta", "history_protection_upgrade", &record); err != nil {
		return ErrIntegrity
	}
	if err := validateProtectionRecord(record, p.scope); err != nil {
		return err
	}
	if record != p.upgrade || string(m.Get([]byte("history_protection_instance"))) != p.instance || !canonicalUUID(p.instance) {
		return ErrIntegrity
	}
	return nil
}

// Missing or zero-length metadata must not turn durable bodies/backups into a
// new empty Store. Check under worker ownership, before bbolt can initialize it.
// An otherwise empty known historical root additionally needs the coordinator's
// durable root-membership/source check; this local footprint is not that proof.
func refuseOrphanedStoreData(dir string) error {
	for _, name := range []string{"blobs", "upgrades"} {
		path := filepath.Join(dir, name)
		if err := platform.CheckNoSymlinks(path); err != nil {
			return err
		}
		files, err := os.ReadDir(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if len(files) > 0 {
			return errors.Join(ErrIntegrity, errors.New("store database is missing or empty but durable data remains"))
		}
	}
	return nil
}
