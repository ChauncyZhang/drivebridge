package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const aiArtifactRetirementKind = "ai_artifact_retained"

type retirementArtifactKey struct {
	entry model.EntryID
	blob  model.BlobID
	role  string
}

func (s *Store) aiRetirementArtifacts(ctx context.Context, tx *bolt.Tx, source string, refs map[model.HistoryArtifactReference]bool, create bool) ([]model.HistoryEvent, error) {
	wanted := map[retirementArtifactKey]bool{}
	entryIDs := map[model.EntryID]bool{}
	for ref, keep := range refs {
		if !keep || ref.MountID != s.scope.MountID || ref.Source != "" && ref.Source != source {
			continue
		}
		if !canonicalUUID(string(ref.EntryID)) || !blobName.MatchString(string(ref.BlobID)) ||
			ref.Role != model.HistoryArtifactDraft && ref.Role != model.HistoryArtifactBundle {
			return nil, ErrIntegrity
		}
		key := retirementArtifactKey{entry: ref.EntryID, blob: ref.BlobID, role: ref.Role}
		wanted[key] = wanted[key] || ref.Source == source
		entryIDs[ref.EntryID] = true
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	events := tx.Bucket([]byte("history_events"))
	receipts := tx.Bucket([]byte("history_receipts"))
	if !canonicalUUID(source) || events == nil || receipts == nil || tx.Bucket([]byte("entries")) == nil {
		return nil, ErrIntegrity
	}
	archived := map[retirementArtifactKey]model.HistoryEvent{}
	entries := map[model.EntryID]model.Entry{}
	if err := events.ForEach(func(key, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var event model.HistoryEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return err
		}
		if !entryIDs[event.Entry.ID] {
			return nil
		}
		if event.Source != source || event.ProfileID != s.scope.ProfileID || event.MountID != s.scope.MountID || event.IdentityHash != s.scope.IdentityHash ||
			event.Entry.ProfileID != s.scope.ProfileID || event.Entry.MountID != s.scope.MountID || event.Sequence == 0 ||
			event.ID != fmt.Sprintf("%s:%d", source, event.Sequence) || string(key) != string(historyKey(event.Sequence)) {
			return ErrIntegrity
		}
		entries[event.Entry.ID] = event.Entry
		if event.Kind != aiArtifactRetirementKind && event.Kind != aiRetirementHistoryKind && string(receipts.Get(key)) != event.ID {
			return nil
		}
		for _, role := range []string{model.HistoryArtifactDraft, model.HistoryArtifactBundle} {
			ref := retirementArtifactKey{entry: event.Entry.ID, role: role, blob: event.Bodies[role]}
			if _, needed := wanted[ref]; needed && event.Sequence > archived[ref].Sequence {
				archived[ref] = event
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	keys := make([]retirementArtifactKey, 0, len(wanted))
	for key := range wanted {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b retirementArtifactKey) int {
		return cmp.Or(cmp.Compare(a.entry, b.entry), cmp.Compare(a.role, b.role), cmp.Compare(a.blob, b.blob))
	})
	var result []model.HistoryEvent
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if event, ok := archived[key]; ok {
			result = append(result, event)
			continue
		}
		entry, err := entryTx(tx, key.entry)
		if errors.Is(err, ErrNotFound) {
			entry, err = entries[key.entry], nil
		}
		if err != nil {
			return nil, err
		}
		if !wanted[key] && entry.ID == "" {
			// No binding or original entry ties this artifact to this root.
			continue
		}
		if !create || entry.ID != key.entry || entry.MountID != s.scope.MountID || entry.ProfileID != s.scope.ProfileID {
			return nil, ErrIntegrity
		}
		if err := s.checkBlob(key.blob); err != nil {
			if os.IsNotExist(err) {
				return nil, errors.Join(ErrNotFound, err)
			}
			return nil, err
		}
		event := model.HistoryEvent{Source: source, ProfileID: s.scope.ProfileID, MountID: s.scope.MountID, IdentityHash: s.scope.IdentityHash,
			Entry: entry, Kind: aiArtifactRetirementKind, At: time.Now().UTC(), Bodies: map[string]model.BlobID{key.role: key.blob}}
		if err := appendAIRetirementHistory(events, &event); err != nil {
			return nil, err
		}
		result = append(result, event)
	}
	return result, nil
}
