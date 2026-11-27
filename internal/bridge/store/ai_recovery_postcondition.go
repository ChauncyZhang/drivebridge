package store

import (
	"context"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// VerifiedAIJobSnapshot uses the same original publication and immutable-blob
// checks as failure reconciliation. A synced status alone is not a proof.
func (s *Store) VerifiedAIJobSnapshot(ctx context.Context, expected model.AIExpected) (sn model.Snapshot, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var er error
		sn, er = verifiedAIJobSnapshotTx(tx, expected)
		return er
	})
	if err != nil {
		return
	}
	verified, err := s.VerifiedSnapshot(ctx, sn.ID)
	if err != nil {
		return model.Snapshot{}, err
	}
	if hashAIFailure(verified) != hashAIFailure(sn) {
		return model.Snapshot{}, model.ErrVersionChanged
	}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		latest, er := verifiedAIJobSnapshotTx(tx, expected)
		if er != nil {
			return er
		}
		if hashAIFailure(latest) != hashAIFailure(sn) {
			return model.ErrVersionChanged
		}
		return nil
	})
	return
}

// VerifiedSnapshot reads an immutable snapshot and hashes all its stored bytes.
// It makes no cloud request and cannot confirm a job by itself.
func (s *Store) VerifiedSnapshot(ctx context.Context, id model.SnapshotID) (sn model.Snapshot, err error) {
	sn, err = s.Snapshot(ctx, id)
	if err != nil {
		return
	}
	seen := map[model.BlobID]bool{}
	for _, blob := range sn.Blobs() {
		if blob == "" || seen[blob] {
			continue
		}
		seen[blob] = true
		if err = s.verifyResolutionBlob(ctx, blob); err != nil {
			return model.Snapshot{}, err
		}
	}
	return
}

func verifiedAIJobSnapshotTx(tx *bolt.Tx, expected model.AIExpected) (sn model.Snapshot, err error) {
	target := expected.Target
	var scope Scope
	if err = get(tx, "meta", "scope", &scope); err != nil {
		return
	}
	if target.JobID == "" || target.NamespaceID != "" || target.MountID != scope.MountID || target.ProfileID != "" && target.ProfileID != scope.ProfileID {
		return sn, model.ErrIdentityChanged
	}
	en, metadata, live, err := aiFailureEntryTx(tx, target.EntryID)
	if err != nil {
		return sn, err
	}
	if !live || metadata.Tombstone || en.FrozenBy != "" || en.MountID != target.MountID || en.Generation != expected.Generation {
		return sn, model.ErrVersionChanged
	}
	identity := scope.IdentityHash
	if en.Kind == model.KindFile && !model.IsMarkdownFile(en) {
		identity = hashAIFailure([]any{scope, en.ID, en.Token, en.Kind})
	}
	if identity == "" || identity != expected.IdentityDigest {
		return sn, model.ErrIdentityChanged
	}
	j, err := jobTx(tx, target.JobID)
	if err != nil {
		return sn, err
	}
	if j.Job.EntryID != target.EntryID || j.Job.Generation != expected.Generation {
		return sn, model.ErrVersionChanged
	}
	return confirmedResolutionSnapshotTx(tx, en, j)
}
