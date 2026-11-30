package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// AITargetOwnership reads the actual scope, original target relationships and
// protocol revision together. It admits no writer and does not repair missing
// records, change a task/entry, resume a job or infer a cloud outcome.
func (s *Store) AITargetOwnership(ctx context.Context, req model.AITargetOwnershipRequest) (out model.AITargetOwnership, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	if s.protection == nil {
		return out, ErrHistoryProtectionRequired
	}
	p, owner, target := s.protection, req.Owner, req.Target
	if owner.ProfileID != p.scope.ProfileID || owner.MountID != p.scope.MountID || owner.IdentityHash != p.scope.IdentityHash || owner.Root != s.dir || owner.ScopeHash != protectionScopeHash(p.scope) || target.MountID != p.scope.MountID || target.ProfileID != "" && target.ProfileID != p.scope.ProfileID || target.EntryID == "" && target.NamespaceID == "" || target.RepositoryID != "" {
		return out, model.ErrIdentityChanged
	}
	if !canonicalUUID(owner.Fence) || !canonicalUUID(owner.ExpectedSource) {
		return out, ErrInvalidState
	}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		if e := s.checkProtectionTx(tx); e != nil {
			return e
		}
		if string(tx.Bucket([]byte("meta")).Get([]byte("history_source"))) != owner.ExpectedSource || owner.ExpectedInstance != "" && p.instance != owner.ExpectedInstance {
			return model.ErrVersionChanged
		}
		for _, name := range []string{"entries", "metadata", "jobs", "conflicts", "namespace"} {
			if tx.Bucket([]byte(name)) == nil {
				return ErrIntegrity
			}
		}
		var en model.Entry
		var e error
		typ, operation := "", ""
		if target.NamespaceID != "" {
			if target.JobID != "" || target.ConflictID != "" {
				return model.ErrIdentityChanged
			}
			var ns namespaceRecord
			if e = get(tx, "namespace", target.NamespaceID, &ns); e != nil {
				return e
			}
			if ns.Op.ID != target.NamespaceID {
				return ErrIntegrity
			}
			switch ns.Op.Kind {
			case "rename", "replace", "delete", "mkdir":
				operation = ns.Op.Kind
			default:
				return ErrIntegrity
			}
			if target.EntryID != "" || ns.Op.Kind == "mkdir" {
				en, e = namespaceAIEntryTx(tx, p.scope, ns, target.EntryID)
				if e != nil {
					return e
				}
			}
			target.EntryID = en.ID
			typ = "namespace_op"
		} else {
			en, e = entryTx(tx, target.EntryID)
			if e != nil {
				return e
			}
			typ = "file_entry"
			if en.Kind == model.KindFolder {
				typ = "directory_entry"
			}
		}
		if target.EntryID != "" && (en.ID != target.EntryID || en.MountID != p.scope.MountID || en.ProfileID != p.scope.ProfileID || !validKind(en.Kind)) || target.Type != "" && target.Type != typ {
			return model.ErrIdentityChanged
		}
		if target.JobID != "" {
			job, e := jobTx(tx, target.JobID)
			if e != nil {
				return e
			}
			if job.Job.ID != target.JobID || job.Job.EntryID != en.ID {
				return model.ErrIdentityChanged
			}
		}
		if target.ConflictID != "" {
			var conflict model.Conflict
			if e := get(tx, "conflicts", string(target.ConflictID), &conflict); e != nil {
				return e
			}
			if conflict.ID != target.ConflictID || conflict.EntryID != en.ID {
				return model.ErrIdentityChanged
			}
		}
		var metadata Metadata
		if en.ID != "" {
			if e := get(tx, "metadata", string(en.ID), &metadata); e != nil {
				return e
			}
		}
		resource := ""
		if en.Token != "" {
			raw, e := json.Marshal([]any{"drivebridge/ai-resource/v1", p.scope.IdentityHash, en.Kind, en.Token})
			if e != nil {
				return e
			}
			h := sha256.Sum256(raw)
			resource = hex.EncodeToString(h[:])
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		target.Type, target.ProfileID = typ, p.scope.ProfileID
		out = model.AITargetOwnership{SchemaVersion: 1, OriginalTarget: req.Target, Target: target, IdentityHash: p.scope.IdentityHash, Root: s.dir, ScopeHash: owner.ScopeHash, Source: owner.ExpectedSource, Instance: p.instance, Revision: uint64(tx.ID()), Fence: owner.Fence, Kind: en.Kind, OperationKind: operation, Generation: en.Generation, Tombstoned: metadata.Tombstone, ResourceHash: resource}
		return nil
	})
	return
}

// ReadAITargetOwnership requires original offline Store ownership. The caller
// additionally excludes startup through the original runtime lock; inability to
// contact a live worker is never sufficient permission to read its database.
func ReadAITargetOwnership(ctx context.Context, dir string, scope Scope, req model.AITargetOwnershipRequest) (out model.AITargetOwnership, err error) {
	err = withReadOnlyProtectedStore(ctx, dir, scope, req.Owner, func(s *Store) error {
		out, err = s.AITargetOwnership(ctx, req)
		return err
	})
	return
}
