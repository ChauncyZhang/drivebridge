package store

import (
	"context"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type cacheSnapshotReferencesKey struct{}

// WithCacheSnapshotReferences carries the references ratified by the account
// coordinator. The caller holds account exclusion through the cache operation.
func WithCacheSnapshotReferences(ctx context.Context, references map[model.HistorySnapshotReference]bool) context.Context {
	return context.WithValue(ctx, cacheSnapshotReferencesKey{}, references)
}

func (s *Store) cacheSnapshotReferences(ctx context.Context, tx *bolt.Tx, keep func(model.SnapshotID, model.EntryID)) {
	refs, _ := ctx.Value(cacheSnapshotReferencesKey{}).(map[model.HistorySnapshotReference]bool)
	if len(refs) == 0 {
		return
	}
	source := string(tx.Bucket([]byte("meta")).Get([]byte("history_source")))
	for ref := range refs {
		if ref.MountID == s.scope.MountID && (ref.Source == "" || ref.Source == source) {
			keep(ref.SnapshotID, ref.EntryID)
		}
	}
}
