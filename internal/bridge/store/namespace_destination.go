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
	if r.Op.Kind != "rename" && r.Op.Kind != "mkdir" || r.Op.State != "finished" || r.LocalReceipt || r.LocalCancel || r.SafeSaveBackup || r.FuseSoftRemove {
		return out, ErrInvalidState
	}
	if !r.ActionPending && !r.CompletedSteps["observed_destination"] {
		return out, ErrInvalidState
	}
	if err = get(tx, "meta", "scope", &out.Scope); err != nil {
		return
	}
	entryID := r.Op.SrcID
	if r.Op.Kind == "mkdir" {
		entryID = r.Op.ResultID
	}
	en, metadata, live, err := aiFailureEntryTx(tx, entryID)
	if err != nil {
		return out, err
	}
	if !live || metadata.Tombstone || en.Token == "" || r.Op.Kind != "mkdir" && en.Remote != r.Op.Dst || en.FrozenBy != "" || en.MountID != out.Scope.MountID {
		return out, model.ErrIdentityChanged
	}
	if r.Op.Kind == "mkdir" {
		if en.Kind != model.KindFolder || !r.CompletedSteps["create_folder"] || namespaceWritePaused(r.Op.Online) || r.Dispatched && r.CloudStep != "rename" {
			return out, model.ErrUnknownResult
		}
		if _, err = namespaceAIEntryTx(tx, out.Scope, r, en.ID); err != nil {
			return out, err
		}
	} else {
		bound := false
		for _, before := range r.Before {
			if before.ID == en.ID && before.Token == en.Token && before.Kind == en.Kind && before.Remote == r.Op.Src {
				bound = true
			}
			if before.ID == en.ID && before.Token == "" && before.Kind == model.KindFolder && en.Kind == model.KindFolder && before.Remote == r.Op.Src {
				late, er := namespaceLateFolderBindingTx(tx, r, en)
				if er != nil {
					return out, er
				}
				bound = bound || late
			}
		}
		if !bound {
			return out, model.ErrIdentityChanged
		}
	}
	out.NamespaceID, out.SourceBinding, out.Entry = id, aiNamespaceFailureBinding(out.Scope, r), en
	out.Name = path.Base(r.Op.Dst)
	if en.Kind == model.KindDocx {
		out.Name = strings.TrimSuffix(out.Name, path.Ext(out.Name))
	}
	if r.Op.Kind == "mkdir" {
		out.Parent, out.ParentToken, err = namespaceCreateParentEntryTx(tx, r, out.Scope)
		return out, err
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
		if !live || parent.Kind != model.KindFolder || parent.Token == "" || parent.FrozenBy != "" || parent.MountID != out.Scope.MountID || parent.ProfileID != out.Scope.ProfileID {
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
		return confirmNamespaceDestinationTx(tx, proof)
	})
}

func confirmNamespaceDestinationTx(tx *bolt.Tx, proof NamespaceDestinationProof) error {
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
	if r.Dispatched && r.Op.Kind != "mkdir" {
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
	if r.Op.Kind == "mkdir" {
		r.CompletedSteps["rename"] = true
		r.Dispatched = false
		if err = put(tx, "namespace", proof.NamespaceID, r); err != nil {
			return err
		}
		return acknowledgeNamespaceActionTx(tx, proof.NamespaceID)
	}
	r.ActionPending = false
	if r.Op.Online != nil {
		r.Op.Online.Resolved = true
	}
	return put(tx, "namespace", proof.NamespaceID, r)
}
