package manager

import (
	"context"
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
			if !model.ValidAITargetOwnership(req, proof) {
				return waiting(ErrInstanceChanged)
			}
			after, afterKey, err := readEndpointAt(o.Root, o.Scope.MountID, o.ConfigFile)
			if err != nil || after != ep || afterKey != key {
				return waiting(errors.Join(ErrInstanceChanged, err))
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
	if !model.ValidAITargetOwnership(req, proof) {
		return waiting(ErrInstanceChanged)
	}
	return aiTargetOwnerSnapshot{Proof: proof, Offline: true}, nil
}
