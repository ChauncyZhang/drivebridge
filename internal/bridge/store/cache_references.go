package store

import (
	"context"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type cacheHistoryReferencesKey struct{}

type cacheHistoryReferences struct {
	snapshots map[model.HistorySnapshotReference]bool
	artifacts map[model.HistoryArtifactReference]bool
}

// WithCacheHistoryReferences carries the references ratified by the account
// coordinator. The caller holds account exclusion through the cache operation.
func WithCacheHistoryReferences(ctx context.Context, snapshots map[model.HistorySnapshotReference]bool, artifacts map[model.HistoryArtifactReference]bool) context.Context {
	return context.WithValue(ctx, cacheHistoryReferencesKey{}, cacheHistoryReferences{snapshots: snapshots, artifacts: artifacts})
}

func (s *Store) cacheSnapshotReferences(ctx context.Context, tx *bolt.Tx, keep func(model.SnapshotID, model.EntryID)) {
	refs, _ := ctx.Value(cacheHistoryReferencesKey{}).(cacheHistoryReferences)
	if len(refs.snapshots) == 0 {
		return
	}
	source := string(tx.Bucket([]byte("meta")).Get([]byte("history_source")))
	for ref, wanted := range refs.snapshots {
		if wanted && ref.MountID == s.scope.MountID && (ref.Source == "" || ref.Source == source) {
			keep(ref.SnapshotID, ref.EntryID)
		}
	}
}

func (s *Store) cacheArtifactReferences(ctx context.Context, tx *bolt.Tx, keep func(model.BlobID)) {
	refs, _ := ctx.Value(cacheHistoryReferencesKey{}).(cacheHistoryReferences)
	if len(refs.artifacts) == 0 {
		return
	}
	source := string(tx.Bucket([]byte("meta")).Get([]byte("history_source")))
	for ref, wanted := range refs.artifacts {
		if wanted && ref.MountID == s.scope.MountID && (ref.Source == "" || ref.Source == source) {
			keep(ref.BlobID)
		}
	}
}
