package store

import (
	"context"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// CheckAICaptureSnapshot is read-only. The publisher owns shared account
// admission through the task commit so cache cleanup cannot interleave after
// this check. The RPC must never wait for settings or re-enter that admission.
func (s *Store) CheckAICaptureSnapshot(ctx context.Context, request model.AICaptureSnapshot) error {
	p := s.protection
	expected := request.Expected
	if p == nil || expected.Target.MountID != p.scope.MountID || expected.Target.ProfileID != p.scope.ProfileID ||
		expected.IdentityDigest != p.scope.IdentityHash || !canonicalUUID(string(expected.Target.EntryID)) || !canonicalUUID(string(request.SnapshotID)) {
		return model.ErrIdentityChanged
	}
	return s.view(ctx, func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		entry, err := entryTx(tx, expected.Target.EntryID)
		if err != nil {
			return err
		}
		if entry.Generation != expected.Generation {
			return model.ErrVersionChanged
		}
		var record snapshotRecord
		if err := get(tx, "snapshots", string(request.SnapshotID), &record); err != nil {
			if errors.Is(err, ErrNotFound) {
				return model.ErrVersionChanged
			}
			return err
		}
		snapshot := record.Snapshot
		if snapshot.ID != request.SnapshotID || snapshot.Token == "" || snapshot.Token != entry.Token ||
			snapshot.ConflictVersion() != expected.RemoteRevision || snapshot.ContentBlob() == "" {
			return model.ErrVersionChanged
		}
		for _, blob := range snapshot.Blobs() {
			if err := s.checkBlob(blob); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}
