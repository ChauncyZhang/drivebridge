package ai

import (
	"context"

	"github.com/rclone/rclone/internal/bridge/model"
)

// OriginalRecoveryObservation identifies an original readback intent and its protected Store.
type OriginalRecoveryObservation struct {
	TaskID         string
	Revision       uint64
	Owner          model.HistoryProtectionRequest
	Target         model.AITarget
	Request        model.AIRecoveryRequest
	ObservePending bool
	RetainedSource bool
}

func (r *Repository) OriginalNamespaceReadback(ctx context.Context, id string, revision uint64, retained bool) (*OriginalRecoveryObservation, error) {
	_, original, err := r.originalRecoveryReadback(ctx, id, revision, retained, false)
	return original, err
}

func (r *Repository) originalRecoveryReadback(ctx context.Context, id string, revision uint64, retained, retired bool) (Task, *OriginalRecoveryObservation, error) {
	if r.protection == nil || r.protection.chargeFence == nil {
		return Task{}, nil, ErrRepositoryProtectionRequired
	}
	task, err := r.Task(ctx, id)
	if err != nil {
		return Task{}, nil, err
	}
	if task.Revision != revision {
		return Task{}, nil, ErrTaskChanged
	}
	if task.targetBinding == nil || task.Apply != nil || task.CompletedRecovery != nil ||
		!originalReceiptReadbackPhase(task, "executing_recovery", "verifying_recovery") ||
		!originalNamespaceObservationIntent(task) && !(retired && originalRetiredRecoveryIntent(task)) {
		return task, nil, nil
	}
	allowed, err := r.canReadOriginalReceipt(ctx, task, retained)
	if err != nil || !allowed {
		return task, nil, err
	}
	return task, &OriginalRecoveryObservation{TaskID: id, Revision: revision, Owner: task.targetBinding.Owner,
		Target: task.Target, Request: *task.Recovery, ObservePending: !retired && !task.CancellationRequested, RetainedSource: retained}, nil
}

// ConfirmOriginalNamespaceReadback retains an exact original completion from
// the original Store. It has no authority to run recovery or learn a rule.
func (r *Repository) ConfirmOriginalNamespaceReadback(ctx context.Context, observation OriginalRecoveryObservation, proof model.AICompletedRecovery) error {
	task, current, err := r.originalRecoveryReadback(ctx, observation.TaskID, observation.Revision, observation.RetainedSource, false)
	if err != nil {
		return err
	}
	if current == nil || *current != observation {
		return ErrTaskChanged
	}
	if !RecoveryReceiptMatches(observation.Request, proof) {
		return ErrEvidenceIntegrity
	}
	task.CompletedRecovery = &proof
	return r.saveOriginalReadback(ctx, task)
}
