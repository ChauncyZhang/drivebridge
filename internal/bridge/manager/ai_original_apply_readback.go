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
		if owner == (ownership{}) {
			evidence, err := m.retiredOriginalAIEvidence(ctx, original.Owner)
			if err != nil || evidence == nil {
				return err
			}
			for _, row := range evidence.Repairs {
				if row.Request.RequestID == original.Apply.RequestID {
					if row.Request != original.Apply {
						return model.ErrVersionChanged
					}
					return repo.ConfirmOriginalApplyReadback(ctx, *original, row.Proof)
				}
			}
			return model.ErrUnknownResult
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
		if owner == (ownership{}) {
			original, err := repo.OriginalRetiredRecoveryReadback(ctx, task.TaskID, task.TaskRevision, retained)
			if err != nil || original == nil {
				return err
			}
			evidence, err := m.retiredOriginalAIEvidence(ctx, original.Owner)
			if err != nil || evidence == nil {
				return err
			}
			for _, row := range evidence.Recoveries {
				if row.Request.ActionID == original.Request.ActionID {
					if row.Request != original.Request {
						return model.ErrVersionChanged
					}
					return repo.ConfirmRetiredRecoveryReadback(ctx, *original, row)
				}
			}
			return model.ErrUnknownResult
		}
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

// A persisted task binding authorizes reading only the exact original
// producer's immutable retirement evidence. No live worker or request sender
// can be constructed from a retired Store.
func (m *Manager) retiredOriginalAIEvidence(ctx context.Context, bound model.HistoryProtectionRequest) (*model.AIRetirementEvidence, error) {
	catalogue, err := m.historyRootSnapshot(ctx, bound.IdentityHash)
	if err != nil {
		return nil, err
	}
	for _, root := range catalogue.Roots {
		if root.State != "retired" || root.Owner.Root != bound.Root || !sameAIPath(root.Owner.ConfigFile, m.ConfigFile()) {
			continue
		}
		if historyOwnerSnapshotRequest(root.Owner, bound.Fence, root.Source) != bound {
			return nil, ErrInstanceChanged
		}
		if _, err := m.historyMaintenanceRootProof(ctx, bound.Fence, []historyRoot{root}); err != nil {
			return nil, err
		}
		return root.Retirement.AI, nil
	}
	return nil, nil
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
