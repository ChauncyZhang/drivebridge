package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const aiRetirementHistoryKind = "ai_snapshot_retained"

type retirementSnapshotKey struct {
	entry model.EntryID
	id    model.SnapshotID
}

// ArchiveAIRetirementSnapshots stages immutable snapshot evidence in the normal
// history outbox. The owner must archive and verify each returned event before
// removing the Store. Repeating this step reuses the same outbox version IDs.
func (s *Store) ArchiveAIRetirementSnapshots(ctx context.Context, refs map[model.HistorySnapshotReference]bool) (events []model.HistoryEvent, err error) {
	if len(refs) == 0 {
		return nil, ctx.Err()
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		events, err = s.aiRetirementHistory(ctx, tx, refs, true)
		return err
	})
	return events, err
}

// ReadAIRetirementHistory rechecks a Store that has already been sealed for
// deletion. It refuses to create missing handoffs on a retired source.
func ReadAIRetirementHistory(ctx context.Context, dir string, scope Scope, req model.HistoryProtectionRequest, refs map[model.HistorySnapshotReference]bool) (events []model.HistoryEvent, err error) {
	err = withReadOnlyProtectedStore(ctx, dir, scope, req, func(s *Store) error {
		return s.view(ctx, func(tx *bolt.Tx) error {
			events, err = s.aiRetirementHistory(ctx, tx, refs, false)
			return err
		})
	})
	return events, err
}

func (s *Store) aiRetirementHistory(ctx context.Context, tx *bolt.Tx, refs map[model.HistorySnapshotReference]bool, create bool) ([]model.HistoryEvent, error) {
	if err := s.checkProtectionTx(tx); err != nil {
		return nil, err
	}
	source := string(tx.Bucket([]byte("meta")).Get([]byte("history_source")))
	wanted := map[retirementSnapshotKey]bool{}
	for ref, keep := range refs {
		if keep && ref.MountID == s.scope.MountID && (ref.Source == "" || ref.Source == source) {
			key := retirementSnapshotKey{entry: ref.EntryID, id: ref.SnapshotID}
			wanted[key] = wanted[key] || ref.Source == source
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	if !canonicalUUID(source) {
		return nil, ErrIntegrity
	}
	recorded := map[retirementSnapshotKey]model.HistoryEvent{}
	type originalObject struct {
		entry model.EntryID
		token string
	}
	originalEntries := map[originalObject]model.Entry{}
	if err := each[model.HistoryEvent](tx, "history_events", func(event model.HistoryEvent) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if event.Source != source || event.MountID != s.scope.MountID || event.ProfileID != s.scope.ProfileID || event.IdentityHash != s.scope.IdentityHash {
			return ErrIntegrity
		}
		if event.Entry.Token != "" {
			originalEntries[originalObject{event.Entry.ID, event.Entry.Token}] = event.Entry
		}
		if event.Kind == aiRetirementHistoryKind {
			if event.RemoteSnapshot == nil || event.ID != fmt.Sprintf("%s:%d", source, event.Sequence) {
				return ErrIntegrity
			}
			key := retirementSnapshotKey{entry: event.Entry.ID, id: event.RemoteSnapshot.ID}
			if _, duplicate := recorded[key]; duplicate {
				return ErrIntegrity
			}
			recorded[key] = event
		}
		return nil
	}); err != nil {
		return nil, err
	}
	ordered := make([]retirementSnapshotKey, 0, len(wanted))
	for key := range wanted {
		ordered = append(ordered, key)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].entry != ordered[j].entry {
			return ordered[i].entry < ordered[j].entry
		}
		return ordered[i].id < ordered[j].id
	})
	var out []model.HistoryEvent
	for _, key := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if original, ok := recorded[key]; ok {
			out = append(out, original)
			continue
		}
		var record snapshotRecord
		if err := get(tx, "snapshots", string(key.id), &record); err != nil {
			if errors.Is(err, ErrNotFound) && !wanted[key] {
				// An unbound original may be kept by a different physical Store.
				continue
			}
			return nil, err
		}
		sn := record.Snapshot
		if !create || sn.ID != key.id || sn.Token == "" || sn.ContentBlob() == "" || record.SavedAt.IsZero() {
			return nil, ErrIntegrity
		}
		e, err := entryTx(tx, key.entry)
		if errors.Is(err, ErrNotFound) || err == nil && e.Token != sn.Token {
			e, err = originalEntries[originalObject{key.entry, sn.Token}], nil
		}
		if err != nil {
			return nil, err
		}
		if e.ID != key.entry || e.MountID != s.scope.MountID || e.ProfileID != s.scope.ProfileID || e.Token != sn.Token {
			return nil, model.ErrIdentityChanged
		}
		for _, blob := range sn.Blobs() {
			if err := s.checkBlob(blob); err != nil {
				return nil, err
			}
		}
		event := model.HistoryEvent{Source: source, ProfileID: s.scope.ProfileID, MountID: s.scope.MountID, IdentityHash: s.scope.IdentityHash,
			Kind: aiRetirementHistoryKind, Entry: e, At: record.SavedAt, RemoteSnapshot: &sn,
			Bodies: map[string]model.BlobID{"remote": sn.ContentBlob()}}
		for role, blob := range map[string]model.BlobID{"remote_xml": sn.XML, "remote_block_map": sn.BlockMap, "ai_bundle": model.BlobID(sn.Bundle.ID)} {
			if blob != "" {
				event.Bodies[role] = blob
			}
		}
		media, err := s.retirementSnapshotMedia(tx, sn)
		if err != nil {
			return nil, err
		}
		if len(media) > 0 {
			event.Media = make(map[string]model.BlobID, len(media))
			for name, blob := range media {
				if name == "" || blob == "" {
					return nil, ErrIntegrity
				}
				if err := s.checkBlob(blob); err != nil {
					return nil, err
				}
				event.Media["remote:"+name] = blob
			}
		}
		bucket := tx.Bucket([]byte("history_events"))
		event.Sequence, err = bucket.NextSequence()
		if err != nil {
			return nil, err
		}
		event.ID = fmt.Sprintf("%s:%d", source, event.Sequence)
		raw, err := json.Marshal(event)
		if err != nil {
			return nil, err
		}
		if err = bucket.Put(historyKey(event.Sequence), raw); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, nil
}

// A legacy captured document may keep downloaded media in a sibling record
// for the same immutable revision. Keep those bytes without replacing the
// original capture's snapshot ID or altering its original metadata.
func (s *Store) retirementSnapshotMedia(tx *bolt.Tx, snapshot model.Snapshot) (map[string]model.BlobID, error) {
	if len(snapshot.DocMedia) != 0 || snapshot.XML == "" {
		return snapshot.DocMedia, nil
	}
	key := historyMediaKey(snapshot)
	var id string
	if err := get(tx, "history_media_cache", key, &id); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var record snapshotRecord
	if err := get(tx, "snapshots", id, &record); err != nil {
		return nil, err
	}
	if string(record.Snapshot.ID) != id || historyMediaKey(record.Snapshot) != key || len(record.Snapshot.DocMedia) == 0 {
		return nil, ErrIntegrity
	}
	return record.Snapshot.DocMedia, nil
}
