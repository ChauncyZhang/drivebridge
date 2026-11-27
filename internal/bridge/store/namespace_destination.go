package store

import (
	"context"
	"path"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// NamespaceDestinationProof captures the original rename/move identity and
// destination parent to recheck after a complete source listing. It is not a
// UI/AI recovery request or permission to mutate cloud.
type NamespaceDestinationProof struct {
	NamespaceID   string
	Scope         Scope
	SourceBinding string
	Entry         model.Entry
	Parent        model.Entry
	ParentToken   string
	Name          string
}

func (s *Store) NamespaceDestinationProof(ctx context.Context, id string) (out NamespaceDestinationProof, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error { var er error; out, er = namespaceDestinationTx(tx, id); return er })
	return
}

func namespaceDestinationTx(tx *bolt.Tx, id string) (out NamespaceDestinationProof, err error) {
	var r namespaceRecord
	if err = get(tx, "namespace", id, &r); err != nil {
		return
	}
	if r.Op.Kind != "rename" || r.Op.State != "finished" || r.LocalReceipt || r.LocalCancel || r.SafeSaveBackup || r.FuseSoftRemove {
		return out, ErrInvalidState
	}
	if !r.ActionPending && !r.CompletedSteps["observed_destination"] {
		return out, ErrInvalidState
	}
	if err = get(tx, "meta", "scope", &out.Scope); err != nil {
		return
	}
	en, metadata, live, err := aiFailureEntryTx(tx, r.Op.SrcID)
	if err != nil {
		return out, err
	}
	if !live || metadata.Tombstone || en.Token == "" || en.Remote != r.Op.Dst || en.FrozenBy != "" || en.MountID != out.Scope.MountID {
		return out, model.ErrIdentityChanged
	}
	bound := false
	for _, before := range r.Before {
		if before.ID == en.ID && before.Token == en.Token && before.Kind == en.Kind && before.Remote == r.Op.Src {
			bound = true
		}
	}
	if !bound {
		return out, model.ErrIdentityChanged
	}
	out.NamespaceID, out.SourceBinding, out.Entry = id, aiNamespaceFailureBinding(out.Scope, r), en
	out.Name = path.Base(r.Op.Dst)
	if en.Kind == model.KindDocx {
		out.Name = strings.TrimSuffix(out.Name, path.Ext(out.Name))
	}
	parentPath := entryParent(en)
	if parentPath == "" {
		out.ParentToken = out.Scope.FolderToken
	} else {
		out.Parent, err = byPath(tx, parentPath)
		if err != nil {
			return out, err
		}
		parent, _, live, er := aiFailureEntryTx(tx, out.Parent.ID)
		if er != nil {
			return out, er
		}
		if !live || parent.Kind != model.KindFolder || parent.Token == "" || parent.FrozenBy != "" {
			return out, model.ErrIdentityChanged
		}
		out.ParentToken = parent.Token
	}
	if out.ParentToken == "" {
		return out, model.ErrUnknownResult
	}
	return
}

// ConfirmNamespaceDestination atomically records the independently observed
// final location/name and retires only the original action. It cannot dispatch.
func (s *Store) ConfirmNamespaceDestination(ctx context.Context, proof NamespaceDestinationProof) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		current, err := namespaceDestinationTx(tx, proof.NamespaceID)
		if err != nil {
			return err
		}
		// CloudName is the cached observation this transaction updates. All other
		// fields, including generation/path/content and parent, must still match.
		current.Entry.CloudName, proof.Entry.CloudName = "", ""
		if current != proof {
			return model.ErrVersionChanged
		}
		var r namespaceRecord
		if err = get(tx, "namespace", proof.NamespaceID, &r); err != nil {
			return err
		}
		if r.Dispatched {
			return model.ErrUnknownResult
		}
		blocked, err := managedNamespaceBlockedTx(tx, r)
		if err != nil {
			return err
		}
		if blocked {
			return ErrBusy
		}
		current.Entry.CloudName = proof.Name
		if err = saveEntry(tx, current.Entry); err != nil {
			return err
		}
		if r.CompletedSteps == nil {
			r.CompletedSteps = map[string]bool{}
		}
		r.CompletedSteps["observed_destination"] = true
		r.ActionPending = false
		if r.Op.Online != nil {
			r.Op.Online.Resolved = true
		}
		return put(tx, "namespace", proof.NamespaceID, r)
	})
}
