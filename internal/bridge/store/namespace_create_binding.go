package store

import (
	"context"
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func namespaceCreateParentEntryTx(tx *bolt.Tx, r namespaceRecord, scope Scope) (parent model.Entry, token string, err error) {
	binding, err := namespaceCreateParentTx(tx, r, scope)
	if err != nil {
		return parent, "", err
	}
	if binding.ID == "" {
		if binding.Token == "" || binding.Token != scope.FolderToken {
			return parent, "", model.ErrIdentityChanged
		}
		return parent, binding.Token, nil
	}
	parent, err = entryTx(tx, binding.ID)
	if err != nil {
		return parent, "", err
	}
	if parent.Kind != model.KindFolder || parent.MountID != scope.MountID || parent.ProfileID != scope.ProfileID || binding.Token != "" && parent.Token != binding.Token {
		return parent, "", model.ErrIdentityChanged
	}
	if parent.FrozenBy != "" {
		return parent, "", ErrFrozen
	}
	if parent.Token == "" {
		return parent, "", ErrBusy
	}
	return parent, parent.Token, nil
}

// NamespaceCreateParent retains the original creation parent even if an
// accepted successor moved the local path before cloud creation began.
func (s *Store) NamespaceCreateParent(ctx context.Context, id string) (out NamespaceDeleteParent, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var r namespaceRecord
		if er := get(tx, "namespace", id, &r); er != nil {
			return er
		}
		if r.Op.ID != id || r.Op.Kind != "mkdir" || r.Op.ResultID == "" || r.Op.State != "finished" || !r.ActionPending || r.LocalCancel || r.LocalReceipt {
			return ErrInvalidState
		}
		var scope Scope
		if er := get(tx, "meta", "scope", &scope); er != nil {
			return er
		}
		entry, er := namespaceAIEntryTx(tx, scope, r, r.Op.ResultID)
		if er != nil {
			return er
		}
		if entry.FrozenBy != "" {
			return ErrFrozen
		}
		parent, token, er := namespaceCreateParentEntryTx(tx, r, scope)
		if er != nil {
			return er
		}
		out = NamespaceDeleteParent{ID: parent.ID, Token: token}
		return nil
	})
	return
}

// Legacy mkdir parent provenance comes from the creation event tied to that
// exact operation, never from today's occupant of the original parent path.
func namespaceCreateParentTx(tx *bolt.Tx, r namespaceRecord, scope Scope) (out NamespaceDeleteParent, err error) {
	if r.CreateParent != nil {
		return *r.CreateParent, nil
	}
	parentPath := entryParent(model.Entry{Remote: r.Op.Dst})
	if parentPath == "" {
		return NamespaceDeleteParent{Token: scope.FolderToken}, nil
	}
	parents := map[model.EntryID]model.HistoryEvent{}
	events := tx.Bucket([]byte("history_events"))
	if events == nil {
		return out, ErrIntegrity
	}
	c := events.Cursor()
	for _, raw := c.First(); raw != nil; _, raw = c.Next() {
		var ev model.HistoryEvent
		if json.Unmarshal(raw, &ev) != nil {
			return out, ErrIntegrity
		}
		if ev.Entry.Kind == model.KindFolder {
			parents[ev.Entry.ID] = ev
		}
		if ev.Deleted || ev.Entry.ID != r.Op.ResultID || ev.Entry.FrozenBy != r.Op.ID || ev.Entry.Remote != r.Op.Dst {
			continue
		}
		if ev.MountID != scope.MountID || ev.ProfileID != scope.ProfileID || ev.IdentityHash != scope.IdentityHash {
			return out, model.ErrIdentityChanged
		}
		found := false
		for _, parent := range parents {
			if parent.Deleted || parent.Entry.Remote != parentPath || parent.Entry.Kind != model.KindFolder {
				continue
			}
			if found || parent.MountID != scope.MountID || parent.ProfileID != scope.ProfileID || parent.IdentityHash != scope.IdentityHash {
				return out, model.ErrIdentityChanged
			}
			out, found = NamespaceDeleteParent{ID: parent.Entry.ID, Token: parent.Entry.Token}, true
		}
		if !found {
			return out, model.ErrUnknownResult
		}
		return out, nil
	}
	return out, model.ErrUnknownResult
}

// A local rename can be committed before its folder is created remotely. The
// later token belongs to that same immutable ResultID only after the original
// earlier mkdir has confirmed its cloud creation. Before remains unchanged.
func namespaceLateFolderBindingTx(tx *bolt.Tx, successor namespaceRecord, en model.Entry) (bound bool, err error) {
	err = each[namespaceRecord](tx, "namespace", func(origin namespaceRecord) error {
		if origin.Op.Kind != "mkdir" || origin.Op.ResultID != en.ID || origin.Ordinal >= successor.Ordinal {
			return nil
		}
		if bound {
			return ErrIntegrity
		}
		if origin.Op.State != "finished" || origin.ActionPending || origin.Dispatched || origin.LocalCancel || origin.LocalReceipt || !origin.CompletedSteps["create_folder"] {
			return model.ErrUnknownResult
		}
		bound = true
		return nil
	})
	return
}
