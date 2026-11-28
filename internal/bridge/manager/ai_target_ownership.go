package manager

import (
	"context"
	"encoding/hex"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

var ErrAITargetOwnershipUnavailable = errors.New("AI target original ownership unavailable")

type aiTargetOwnerSnapshot struct {
	Proof          model.AITargetOwnership
	WorkerInstance string
	Offline        bool
}

func validAITargetOwner(req model.AITargetOwnershipRequest, proof model.AITargetOwnership) bool {
	o := req.Owner
	if proof.SchemaVersion != 1 || proof.OriginalTarget != req.Target || proof.Root != o.Root || proof.ScopeHash != o.ScopeHash || proof.Source != o.ExpectedSource || proof.Fence != o.Fence || proof.IdentityHash != o.IdentityHash || !validID(proof.Instance) || proof.Revision == 0 || o.ExpectedInstance != "" && proof.Instance != o.ExpectedInstance {
		return false
	}
	want := req.Target
	if want.ProfileID != "" && want.ProfileID != o.ProfileID || want.MountID != o.MountID || want.EntryID == "" && want.NamespaceID == "" || want.RepositoryID != "" {
		return false
	}
	if want.EntryID == "" && (proof.Kind != "" || proof.Generation != 0 || proof.ResourceHash != "" || proof.Tombstoned) {
		return false
	}
	typ := "file_entry"
	switch proof.Kind {
	case model.KindDocx, model.KindFile:
	case model.KindFolder:
		typ = "directory_entry"
	case "":
		if want.EntryID != "" || want.NamespaceID == "" || proof.ResourceHash != "" || proof.Generation != 0 || proof.Tombstoned {
			return false
		}
	default:
		return false
	}
	if want.NamespaceID != "" {
		if want.JobID != "" || want.ConflictID != "" {
			return false
		}
		typ = "namespace_op"
		switch proof.OperationKind {
		case "rename", "replace", "delete", "mkdir":
		default:
			return false
		}
	} else if proof.OperationKind != "" {
		return false
	}
	if want.Type != "" && want.Type != typ {
		return false
	}
	want.Type, want.ProfileID = typ, o.ProfileID
	if proof.Target != want {
		return false
	}
	if proof.ResourceHash != "" {
		raw, err := hex.DecodeString(proof.ResourceHash)
		if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != proof.ResourceHash {
			return false
		}
	}
	return true
}

// resolveAITargetOwner uses the recorded original root, source and config. A
// missing RPC can only fall back after acquiring both original runtime and
// Store ownership; it never opens a live writer or the caller's current root.
// This only reads facts. A later binding/reference commit still needs outer
// account admission, original-task CAS and fresh owner validation.
func (m *Manager) resolveAITargetOwner(ctx context.Context, o ownership, req model.AITargetOwnershipRequest) (out aiTargetOwnerSnapshot, err error) {
	waiting := func(e error) (aiTargetOwnerSnapshot, error) {
		return aiTargetOwnerSnapshot{}, errors.Join(ErrAITargetOwnershipUnavailable, e)
	}
	if err = ctx.Err(); err != nil {
		return waiting(err)
	}
	if err = validateInstallationOwner(o); err != nil {
		return waiting(err)
	}
	want := historyOwnerSnapshotRequest(o, req.Owner.Fence, req.Owner.ExpectedSource)
	want.ExpectedInstance = req.Owner.ExpectedInstance
	if want != req.Owner || !validID(req.Owner.Fence) || !validID(req.Owner.ExpectedSource) {
		return waiting(ErrConfig)
	}
	ep, key, endpointErr := readEndpointAt(o.Root, o.Scope.MountID, o.ConfigFile)
	if endpointErr == nil {
		var proof model.AITargetOwnership
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = callEndpoint(readCtx, ep, key, "/ai/target-owner", req, &proof)
		cancel()
		if err == nil {
			if !validAITargetOwner(req, proof) {
				return waiting(ErrInstanceChanged)
			}
			return aiTargetOwnerSnapshot{Proof: proof, WorkerInstance: ep.InstanceID}, nil
		}
	}
	if err = ctx.Err(); err != nil {
		return waiting(err)
	}
	original := &Manager{domain: m.domain, options: Options{ConfigFile: o.ConfigFile}}
	lock, err := privateLock(original.runtimeLockPath(o.Scope.MountID))
	if err != nil {
		return waiting(err)
	}
	defer lock.Close()
	ok, err := lock.TryLock()
	if err != nil {
		return waiting(err)
	}
	if !ok {
		return waiting(ErrPending)
	}
	proof, err := store.ReadAITargetOwnership(ctx, o.Root, o.Scope, req)
	if err != nil {
		return waiting(err)
	}
	if !validAITargetOwner(req, proof) {
		return waiting(ErrInstanceChanged)
	}
	return aiTargetOwnerSnapshot{Proof: proof, Offline: true}, nil
}
