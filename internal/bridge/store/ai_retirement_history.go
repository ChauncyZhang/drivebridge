package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const aiRetirementHistoryKind = "ai_snapshot_retained"

type retirementSnapshotKey struct {
	entry model.EntryID
	id    model.SnapshotID
}

// ArchiveAIRetirementHistory stages immutable evidence in the normal history
// outbox, reusing suitable original events. The owner must independently
// verify every returned archive version before deleting this Store.
func (s *Store) ArchiveAIRetirementHistory(ctx context.Context, refs map[model.HistorySnapshotReference]bool, artifacts map[model.HistoryArtifactReference]bool) (events []model.HistoryEvent, err error) {
	err = s.update(ctx, func(tx *bolt.Tx) error {
		events, err = s.aiRetirementHistory(ctx, tx, refs, artifacts, true)
		return err
	})
	return events, err
}

// ReadAIRetirementHistory rechecks a Store that has already been sealed for
// deletion. It refuses to create missing handoffs on a retired source.
func ReadAIRetirementHistory(ctx context.Context, dir string, scope Scope, req model.HistoryProtectionRequest, refs map[model.HistorySnapshotReference]bool, artifacts map[model.HistoryArtifactReference]bool) (events []model.HistoryEvent, err error) {
	err = withReadOnlyProtectedStore(ctx, dir, scope, req, func(s *Store) error {
		return s.view(ctx, func(tx *bolt.Tx) error {
			events, err = s.aiRetirementHistory(ctx, tx, refs, artifacts, false)
			return err
		})
	})
	return events, err
}

func (s *Store) aiRetirementHistory(ctx context.Context, tx *bolt.Tx, refs map[model.HistorySnapshotReference]bool, artifacts map[model.HistoryArtifactReference]bool, create bool) ([]model.HistoryEvent, error) {
	if err := s.checkProtectionTx(tx); err != nil {
		return nil, err
	}
	source := string(tx.Bucket([]byte("meta")).Get([]byte("history_source")))
	rules, err := s.ruleRetirementReferences(ctx, tx, source)
	if err != nil {
		return nil, err
	}
	if len(rules.snapshots) != 0 {
		allSnapshots, allArtifacts := make(map[model.HistorySnapshotReference]bool), make(map[model.HistoryArtifactReference]bool)
		maps.Copy(allSnapshots, refs)
		maps.Copy(allSnapshots, rules.snapshots)
		maps.Copy(allArtifacts, artifacts)
		maps.Copy(allArtifacts, rules.artifacts)
		refs, artifacts = allSnapshots, allArtifacts
	}
	events, err := s.aiRetirementSnapshots(ctx, tx, source, refs, create)
	if err != nil {
		return nil, err
	}
	material, err := s.aiRetirementArtifacts(ctx, tx, source, artifacts, create)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(events))
	for _, event := range events {
		seen[event.ID] = true
	}
	for _, event := range material {
		if !seen[event.ID] {
			events = append(events, event)
			seen[event.ID] = true
		}
	}
	if err := recordRuleRetirementVersions(tx, events, rules, create); err != nil {
		return nil, err
	}
	return events, nil
}

func (s *Store) aiRetirementSnapshots(ctx context.Context, tx *bolt.Tx, source string, refs map[model.HistorySnapshotReference]bool, create bool) ([]model.HistoryEvent, error) {
	wanted := map[retirementSnapshotKey]bool{}
	entryIDs := map[model.EntryID]bool{}
	for ref, keep := range refs {
		if keep && ref.MountID == s.scope.MountID && (ref.Source == "" || ref.Source == source) {
			key := retirementSnapshotKey{entry: ref.EntryID, id: ref.SnapshotID}
			wanted[key] = wanted[key] || ref.Source == source
			entryIDs[ref.EntryID] = true
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	if !canonicalUUID(source) {
		return nil, ErrIntegrity
	}
	for _, name := range []string{"history_events", "history_receipts", "snapshots", "entries", "history_media_cache"} {
		if tx.Bucket([]byte(name)) == nil {
			return nil, ErrIntegrity
		}
	}
	recorded := map[retirementSnapshotKey]model.HistoryEvent{}
	archived := map[retirementSnapshotKey]model.HistoryEvent{}
	events := tx.Bucket([]byte("history_events"))
	receipts := tx.Bucket([]byte("history_receipts"))
	type originalObject struct {
		entry model.EntryID
		token string
	}
	originalEntries := map[originalObject]model.Entry{}
	if err := events.ForEach(func(keyBytes, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var event model.HistoryEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return err
		}
		if event.Source != source || event.MountID != s.scope.MountID || event.ProfileID != s.scope.ProfileID || event.IdentityHash != s.scope.IdentityHash ||
			event.Sequence == 0 || string(historyKey(event.Sequence)) != string(keyBytes) {
			return ErrIntegrity
		}
		if !entryIDs[event.Entry.ID] {
			return nil
		}
		if event.Entry.Token != "" {
			originalEntries[originalObject{event.Entry.ID, event.Entry.Token}] = event.Entry
		}
		if event.Kind == aiRetirementHistoryKind {
			if event.RemoteSnapshot == nil || event.ID != fmt.Sprintf("%s:%d", source, event.Sequence) {
				return ErrIntegrity
			}
			key := retirementSnapshotKey{entry: event.Entry.ID, id: event.RemoteSnapshot.ID}
			if _, referenced := wanted[key]; !referenced {
				return nil
			}
			if _, duplicate := recorded[key]; duplicate {
				return ErrIntegrity
			}
			recorded[key] = event
			return nil
		}
		if event.Entry.MountID != s.scope.MountID || event.Entry.ProfileID != s.scope.ProfileID {
			return nil
		}
		for _, snapshot := range []*model.Snapshot{event.RemoteSnapshot, event.LocalSnapshot, event.ConflictRemoteSnapshot} {
			if snapshot == nil {
				continue
			}
			key := retirementSnapshotKey{entry: event.Entry.ID, id: snapshot.ID}
			if _, referenced := wanted[key]; !referenced {
				continue
			}
			// The original Store confirms this snapshot belonged to it even
			// when the task did not yet have a source binding.
			wanted[key] = true
			if event.Sequence > archived[key].Sequence && event.ID == fmt.Sprintf("%s:%d", source, event.Sequence) &&
				string(receipts.Get(keyBytes)) == event.ID && historyEventCoversSnapshot(event, *snapshot) {
				archived[key] = event
			}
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
	reused := map[string]bool{}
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
			if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			if original, ok := archived[key]; ok {
				if !reused[original.ID] {
					reused[original.ID] = true
					out = append(out, original)
				}
				continue
			}
			if wanted[key] {
				return nil, err
			}
			// An unbound original may be kept by a different physical Store.
			continue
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
		if err := appendAIRetirementHistory(events, &event); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, nil
}

func appendAIRetirementHistory(events *bolt.Bucket, event *model.HistoryEvent) error {
	seq, err := events.NextSequence()
	if err != nil {
		return err
	}
	event.Sequence, event.ID = seq, fmt.Sprintf("%s:%d", event.Source, seq)
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return events.Put(historyKey(seq), raw)
}

// An old history event can name a snapshot without archiving every body it
// referenced. Reuse it only when the complete dependency set is in that event.
func historyEventCoversSnapshot(event model.HistoryEvent, snapshot model.Snapshot) bool {
	if snapshot.Token == "" || snapshot.ContentBlob() == "" {
		return false
	}
	bodies := map[model.BlobID]bool{}
	for _, blob := range event.Blobs() {
		bodies[blob] = true
	}
	for _, blob := range snapshot.Blobs() {
		if blob != "" && !bodies[blob] {
			return false
		}
	}
	return true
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
