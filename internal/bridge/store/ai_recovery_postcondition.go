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
func (s *Store) VerifiedSnapshot(ctx context.Context, id model.SnapshotID) (model.Snapshot, error) {
	return s.verifySnapshot(ctx, id, s.verifyResolutionBlob)
}

func (s *Store) verifySnapshot(ctx context.Context, id model.SnapshotID, verify func(context.Context, model.BlobID) error) (sn model.Snapshot, err error) {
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
		if err = verify(ctx, blob); err != nil {
			return model.Snapshot{}, err
		}
	}
	return
}

func verifiedAIJobSnapshotTx(tx *bolt.Tx, expected model.AIExpected) (sn model.Snapshot, err error) {
	en, j, err := aiRecoveryJobIdentityTx(tx, expected)
	if err != nil {
		return sn, err
	}
	return confirmedResolutionSnapshotTx(tx, en, j)
}

// ValidateAIRecoveryJobIdentity checks only the original job/entry binding,
// including an unbound resource becoming owned through its original creation
// journal. It does not establish completion or permit a cloud write.
func (s *Store) ValidateAIRecoveryJobIdentity(ctx context.Context, expected model.AIExpected) error {
	return s.view(ctx, func(tx *bolt.Tx) error { _, _, err := aiRecoveryJobIdentityTx(tx, expected); return err })
}

func aiRecoveryJobIdentityTx(tx *bolt.Tx, expected model.AIExpected) (en model.Entry, j jobRecord, err error) {
	target := expected.Target
	var scope Scope
	if err = get(tx, "meta", "scope", &scope); err != nil {
		return
	}
	if target.JobID == "" || target.NamespaceID != "" || target.MountID != scope.MountID || target.ProfileID != "" && target.ProfileID != scope.ProfileID {
		return en, j, model.ErrIdentityChanged
	}
	en, metadata, live, err := aiFailureEntryTx(tx, target.EntryID)
	if err != nil {
		return en, j, err
	}
	if !live || metadata.Tombstone || en.FrozenBy != "" || en.MountID != target.MountID || en.Generation != expected.Generation {
		return en, j, model.ErrVersionChanged
	}
	j, err = jobTx(tx, target.JobID)
	if err != nil {
		return
	}
	if j.Superseded || j.LocalReceipt || j.Job.EntryID != target.EntryID || j.Job.Generation != expected.Generation {
		return en, j, model.ErrVersionChanged
	}
	identity := scope.IdentityHash
	if en.Kind == model.KindFile && !model.IsMarkdownFile(en) {
		identity = hashAIFailure([]any{scope, en.ID, en.Token, en.Kind})
		if en.Token != "" && expected.IdentityDigest == hashAIFailure([]any{scope, en.ID, "", en.Kind}) {
			op, er := createForJobTx(tx, j.Job.ID)
			owned := op.State == "bound" || op.State == "renaming" || op.State == "finished"
			if er == nil && owned && op.Token == en.Token && op.EntryID == en.ID && op.JobID == j.Job.ID && op.Generation == expected.Generation && op.Kind == en.Kind && op.Input == j.Job.Local && op.Bundle == j.Job.Bundle && op.ParentToken != "" && op.TemporaryName != "" && (op.CandidateToken == "" || op.CandidateToken == en.Token) {
				identity = expected.IdentityDigest
			}
		}
	}
	if identity == "" || identity != expected.IdentityDigest {
		return en, j, model.ErrIdentityChanged
	}
	return
}
