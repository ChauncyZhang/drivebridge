package store

import (
	"context"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// namespaceAIEntryTx resolves membership from the original operation, never
// from a matching path or a replacement object. A prepared mkdir has no result
// yet; callers may inspect its ownership but cannot capture an entry for it.
func namespaceAIEntryTx(tx *bolt.Tx, scope Scope, r namespaceRecord, wanted model.EntryID) (en model.Entry, err error) {
	switch r.Op.Kind {
	case "mkdir":
		if r.Op.ResultID == "" {
			if wanted != "" {
				return en, model.ErrIdentityChanged
			}
			return en, nil
		}
		if wanted != "" && wanted != r.Op.ResultID {
			return en, model.ErrIdentityChanged
		}
		var live bool
		en, _, live, err = aiFailureEntryTx(tx, r.Op.ResultID)
		if err != nil {
			return en, err
		}
		if !live || en.Kind != model.KindFolder {
			return en, model.ErrIdentityChanged
		}
		indexed, er := byPath(tx, en.Remote)
		if er != nil || indexed.ID != en.ID {
			return en, model.ErrIdentityChanged
		}
	case "rename", "replace", "delete":
		for _, before := range r.Before {
			if wanted == "" && en.ID == "" || wanted != "" && before.ID == wanted {
				if en.ID != "" {
					return en, ErrIntegrity
				}
				en = before
			}
		}
		if en.ID == "" && wanted != "" {
			return en, model.ErrIdentityChanged
		}
	default:
		return en, ErrIntegrity
	}
	if en.ID != "" && (en.MountID != scope.MountID || en.ProfileID != scope.ProfileID || !validKind(en.Kind)) {
		return en, model.ErrIdentityChanged
	}
	return en, nil
}

// AINamespaceContext atomically reads the exact original journal and its
// associated entry. It does not acknowledge an operation or observe the cloud.
func (s *Store) AINamespaceContext(ctx context.Context, target model.AITarget) (work NamespaceWork, en model.Entry, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var scope Scope
		if er := get(tx, "meta", "scope", &scope); er != nil {
			return er
		}
		if target.NamespaceID == "" || target.MountID != scope.MountID || target.ProfileID != "" && target.ProfileID != scope.ProfileID || target.Type != "" && target.Type != "namespace_op" || target.JobID != "" || target.ConflictID != "" || target.RepositoryID != "" {
			return model.ErrIdentityChanged
		}
		var r namespaceRecord
		if er := get(tx, "namespace", target.NamespaceID, &r); er != nil {
			return er
		}
		if r.Op.ID != target.NamespaceID {
			return ErrIntegrity
		}
		var er error
		en, er = namespaceAIEntryTx(tx, scope, r, target.EntryID)
		if er != nil {
			return er
		}
		if en.ID == "" {
			return ErrNotFound
		}
		work = namespaceWork(r)
		return nil
	})
	return
}
