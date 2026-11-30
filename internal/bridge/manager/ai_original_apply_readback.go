package manager

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

type originalNamespaceReceiptRequest struct {
	Request        model.AIRecoveryRequest `json:"request"`
	ObservePending bool                    `json:"observe_pending,omitempty"`
}

func (m *Manager) observeOriginalAIReceipt(ctx context.Context, repo *ai.Repository, task ai.HistoricalTaskObservation, owner ownership, retained bool) error {
	if task.HasApply {
		original, err := repo.OriginalApplyReadback(ctx, task.TaskID, task.TaskRevision, retained)
		if err != nil || original == nil {
			return err
		}
		var proof model.AICompletedRepair
		if err := m.readOriginalAIReceipt(ctx, owner, original.Owner, original.Target, "/ai/completed", struct {
			ID string `json:"id"`
		}{original.Apply.RequestID}, &proof); err != nil {
			return err
		}
		return repo.ConfirmOriginalApplyReadback(ctx, *original, proof)
	}
	if task.HasRecovery {
		original, err := repo.OriginalNamespaceReadback(ctx, task.TaskID, task.TaskRevision, retained)
		if err != nil || original == nil {
			return err
		}
		var proof model.AICompletedRecovery
		if err := m.readOriginalAIReceipt(ctx, owner, original.Owner, original.Target, "/ai/original-namespace-receipt",
			originalNamespaceReceiptRequest{Request: original.Request, ObservePending: original.ObservePending}, &proof); err != nil {
			return err
		}
		return repo.ConfirmOriginalNamespaceReadback(ctx, *original, proof)
	}
	return nil
}

func (m *Manager) readOriginalAIReceipt(ctx context.Context, owner ownership, bound model.HistoryProtectionRequest, target model.AITarget,
	route string, input, proof any) error {
	request := historyOwnerSnapshotRequest(owner, bound.Fence, bound.ExpectedSource)
	if request != bound {
		return ErrInstanceChanged
	}
	request.Fence = uuid.NewString()
	ep, key, err := readEndpointAt(owner.Root, owner.Scope.MountID, owner.ConfigFile)
	if err != nil {
		return err
	}
	verified, err := m.resolveAITargetOwner(ctx, owner, model.AITargetOwnershipRequest{Owner: request, Target: target})
	if err != nil || verified.Offline || verified.WorkerInstance != ep.InstanceID {
		return errors.Join(ErrInstanceChanged, err)
	}
	if err := callEndpoint(ctx, ep, key, route, input, proof); err != nil {
		return err
	}
	after, afterKey, err := readEndpointAt(owner.Root, owner.Scope.MountID, owner.ConfigFile)
	if err != nil || after != ep || afterKey != key {
		return errors.Join(ErrInstanceChanged, err)
	}
	return nil
}
