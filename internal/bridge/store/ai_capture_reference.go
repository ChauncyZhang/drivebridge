package store

import (
	"context"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// CheckAICaptureReferences is read-only. The publisher owns the account fence
// through the task commit. This Worker RPC never re-enters that admission.
func (s *Store) CheckAICaptureReferences(ctx context.Context, request model.AICaptureReferences) error {
	p := s.protection
	expected := request.Expected
	if p == nil || expected.Target.MountID != p.scope.MountID || expected.Target.ProfileID != p.scope.ProfileID ||
		!canonicalUUID(string(expected.Target.EntryID)) || request.SnapshotID != "" && !canonicalUUID(string(request.SnapshotID)) ||
		request.SnapshotID == "" && !request.HasArtifacts() {
		return model.ErrIdentityChanged
	}
	err := s.view(ctx, func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		entry, identity, err := captureReferenceEntryTx(tx, p.scope, expected.Target)
		if err != nil {
			return err
		}
		if identity != expected.IdentityDigest {
			return model.ErrIdentityChanged
		}
		if entry.Generation != expected.Generation {
			return model.ErrVersionChanged
		}
		if err := checkCaptureDraftTx(tx, expected); err != nil {
			return err
		}
		if expected.Bundle != (model.AIBundleRef{}) {
			if !validBundle(expected.Bundle) || !blobName.MatchString(expected.InputHash) {
				return ErrIntegrity
			}
			var pinned model.AIBundleRef
			if err := get(tx, "ai_pins", "capture:"+expected.InputHash, &pinned); err != nil {
				return err
			}
			if pinned != expected.Bundle {
				return model.ErrVersionChanged
			}
		}
		if request.SnapshotID == "" {
			return ctx.Err()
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
	if err != nil {
		return err
	}
	for _, id := range []model.BlobID{model.BlobID(expected.DraftHash), model.BlobID(expected.Bundle.ID)} {
		if id != "" {
			if err := checkBlobDigest(ctx, id, s.readBlobUnderProtection); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func captureReferenceEntryTx(tx *bolt.Tx, scope Scope, target model.AITarget) (model.Entry, string, error) {
	if target.NamespaceID != "" {
		var namespace namespaceRecord
		if err := get(tx, "namespace", target.NamespaceID, &namespace); err != nil {
			return model.Entry{}, "", err
		}
		if namespace.Op.ID != target.NamespaceID {
			return model.Entry{}, "", ErrIntegrity
		}
		entry, err := namespaceAIEntryTx(tx, scope, namespace, target.EntryID)
		return entry, AICaptureIdentity(scope, entry, target), err
	}
	entry, err := entryTx(tx, target.EntryID)
	if err != nil {
		return entry, "", err
	}
	if entry.ID != target.EntryID || entry.MountID != scope.MountID || entry.ProfileID != scope.ProfileID {
		return entry, "", model.ErrIdentityChanged
	}
	return entry, AICaptureIdentity(scope, entry, target), nil
}

// AICaptureIdentity preserves the identity used in saved capture and action
// evidence. Metadata targets bind the original object inside their Store scope.
func AICaptureIdentity(scope Scope, entry model.Entry, target model.AITarget) string {
	switch {
	case target.NamespaceID != "" || entry.Kind == model.KindFile && !model.IsMarkdownFile(entry):
		return hashAIFailure([]any{scope, entry.ID, entry.Token, entry.Kind})
	case entry.Kind == model.KindFolder:
		return hashAIFailure([]any{scope, entry.ID, entry.Token, entry.Remote})
	default:
		return scope.IdentityHash
	}
}

func checkCaptureDraftTx(tx *bolt.Tx, expected model.AIExpected) error {
	target := expected.Target
	if target.ConflictID == "" {
		if expected.DraftHash != "" || expected.DraftEdited {
			return model.ErrVersionChanged
		}
		return nil
	}
	var conflict model.Conflict
	if err := get(tx, "conflicts", string(target.ConflictID), &conflict); err != nil {
		return err
	}
	edited := conflict.DraftEdited || conflict.Draft != "" && conflict.Draft != conflict.Local
	if conflict.ID != target.ConflictID || conflict.Resolved || conflict.EntryID != target.EntryID ||
		conflict.Generation != expected.Generation || string(conflict.Draft) != expected.DraftHash || edited != expected.DraftEdited {
		return model.ErrVersionChanged
	}
	return nil
}
