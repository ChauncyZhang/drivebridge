package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

// ReadHistoryProtectionSnapshot is the offline, strictly read-only counterpart
// of the worker RPC. It requires exclusive original worker.lock ownership and
// never calls Open/BindScope, recovers jobs, rotates an instance, or migrates a
// legacy floor. The coordinator must also exclude worker startup via its runtime
// lock and keep its account publication fence through validation/publication.
func ReadHistoryProtectionSnapshot(ctx context.Context, dir string, scope Scope, req model.HistoryProtectionRequest) (out model.HistoryProtectionSnapshot, err error) {
	err = withReadOnlyProtectedStore(ctx, dir, scope, req, func(s *Store) error {
		out, err = s.HistoryProtectionSnapshot(ctx, req)
		return err
	})
	return
}

// ReadHistoryRetirementSnapshot seals a fully archived Store without opening
// a writer or accepting a new source. The owning runtime is already stopped.
func ReadHistoryRetirementSnapshot(ctx context.Context, dir string, scope Scope, req model.HistoryProtectionRequest) (out model.HistoryRetirementSnapshot, err error) {
	err = withReadOnlyProtectedStore(ctx, dir, scope, req, func(s *Store) error {
		proof, err := s.HistoryProtectionSnapshot(ctx, req)
		if err != nil {
			return err
		}
		if proof.SchemaVersion != 1 {
			return ErrHistoryProtectionRequired
		}
		status, err := s.HistoryStatus(ctx)
		if err != nil {
			return err
		}
		if status.Pending != 0 || status.Archived != proof.Protection.Acknowledged {
			return model.ErrVersionChanged
		}
		evidence, err := s.aiRetirementEvidence(ctx, func(ctx context.Context, id model.SnapshotID) (model.Snapshot, error) {
			return s.verifySnapshot(ctx, id, s.verifyOfflineResolutionBlob)
		})
		if err != nil {
			return err
		}
		out = model.HistoryRetirementSnapshot{HistoryProtectionSnapshot: proof, AI: &evidence}
		return nil
	})
	return
}

// The strictly read-only Store already holds the original worker lock.
// Verify bytes without opening a writer or acquiring another reference lease.
func (s *Store) verifyOfflineResolutionBlob(ctx context.Context, id model.BlobID) error {
	if err := s.checkBlob(id); err != nil {
		return err
	}
	f, err := os.Open(s.blobPath(id))
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyResolutionBytes(ctx, id, f)
}

// Offline readers require the same original lock and strict protocol
// validation. This helper creates no files and never invokes Store.Open.
func withReadOnlyProtectedStore(ctx context.Context, dir string, scope Scope, req model.HistoryProtectionRequest, read func(*Store) error) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	if !validScope(scope) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || req.ProfileID != scope.ProfileID || req.MountID != scope.MountID || req.IdentityHash != scope.IdentityHash || req.Root != dir || req.ScopeHash != protectionScopeHash(scope) {
		return model.ErrIdentityChanged
	}
	if !canonicalUUID(req.Fence) || !canonicalUUID(req.ExpectedSource) {
		return ErrInvalidState
	}
	// Require both existing files before opening even the ownership lock. Its
	// flags deliberately omit O_CREATE, so vanished known state stays missing.
	var before os.FileInfo
	for _, name := range []string{"store.db", "worker.lock"} {
		path := filepath.Join(dir, name)
		if err = platform.CheckNoSymlinks(path); err != nil {
			return err
		}
		info, e := os.Lstat(path)
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() || name == "store.db" && info.Size() == 0 {
			return ErrIntegrity
		}
		if name == "worker.lock" {
			before = info
		}
	}
	lock := flock.New(filepath.Join(dir, "worker.lock"), flock.SetFlag(os.O_RDWR))
	defer lock.Close()
	ok, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return ErrLocked
	}
	held, e := lock.Stat()
	named, statErr := os.Lstat(filepath.Join(dir, "worker.lock"))
	if err = errors.Join(e, statErr, platform.CheckNoSymlinks(filepath.Join(dir, "worker.lock")), ctx.Err()); err != nil {
		return err
	}
	if !os.SameFile(before, held) || !os.SameFile(held, named) {
		return ErrIntegrity
	}
	// No legitimate writer can own the database after the original lock was
	// acquired. Bound a nonparticipating database owner rather than hanging.
	timeout := 100 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < timeout {
		timeout = time.Until(deadline)
	}
	if timeout <= 0 {
		return ctx.Err()
	}
	db, err := bolt.Open(filepath.Join(dir, "store.db"), 0600, &bolt.Options{ReadOnly: true, Timeout: timeout})
	if err != nil {
		return err
	}
	defer db.Close()
	p := &storeProtection{scope: scope, source: req.ExpectedSource}
	err = db.View(func(tx *bolt.Tx) error {
		meta := tx.Bucket([]byte("meta"))
		if meta == nil || !protectedStoreSchema(string(meta.Get([]byte("schema_version")))) {
			return ErrHistoryProtectionRequired
		}
		if err := validateProtectionScopeTx(tx, scope); err != nil {
			return err
		}
		if err := get(tx, "meta", "history_protection_upgrade", &p.upgrade); err != nil {
			return errors.Join(ErrIntegrity, err)
		}
		if err := validateProtectionRecord(p.upgrade, scope); err != nil {
			return err
		}
		p.instance = string(meta.Get([]byte("history_protection_instance")))
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	s := &Store{db: db, dir: dir, scope: scope, bound: true, protection: p}
	return read(s)
}
