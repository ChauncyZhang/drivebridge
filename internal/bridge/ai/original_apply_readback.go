package ai

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// OriginalApplyObservation identifies a retained request and its exact Store.
type OriginalApplyObservation struct {
	TaskID         string
	Revision       uint64
	Owner          model.HistoryProtectionRequest
	Target         model.AITarget
	Apply          model.AIApplyRequest
	RetainedSource bool
}

func (r *Repository) OriginalApplyReadback(ctx context.Context, id string, revision uint64, retained bool) (*OriginalApplyObservation, error) {
	_, original, err := r.originalApplyReadback(ctx, id, revision, retained)
	return original, err
}

func (r *Repository) originalApplyReadback(ctx context.Context, id string, revision uint64, retained bool) (Task, *OriginalApplyObservation, error) {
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
	if task.targetBinding == nil || task.Apply == nil || task.Recovery != nil || task.Completed != nil || !originalReceiptReadbackPhase(task, "executing", "verifying") {
		return task, nil, nil
	}
	apply, target := task.Apply, task.ActionTarget()
	expected := apply.Expected.Target
	if !repositoryUUID(apply.RequestID) || !repositoryUUID(apply.ValidationID) ||
		!repositoryHash(apply.CandidateHash) || !repositoryHash(apply.Expected.InputHash) || apply.Expected.IdentityDigest == "" ||
		expected.MountID != target.MountID || expected.EntryID == "" || expected.EntryID != target.EntryID ||
		expected.NamespaceID != "" || !taskTargetShapeMatches(task, expected) ||
		(target.JobID != "" && target.JobID != expected.JobID) || (target.ConflictID != "" && target.ConflictID != expected.ConflictID) {
		return Task{}, nil, ErrEvidenceIntegrity
	}
	allowed, err := r.canReadOriginalReceipt(ctx, task, retained)
	if err != nil || !allowed {
		return task, nil, err
	}
	return task, &OriginalApplyObservation{TaskID: id, Revision: revision, Owner: task.targetBinding.Owner,
		Target: task.Target, Apply: *apply, RetainedSource: retained}, nil
}

func (r *Repository) canReadOriginalReceipt(ctx context.Context, task Task, retained bool) (bool, error) {
	var admitted bool
	err := r.view(ctx, func(tx *bolt.Tx) error {
		var persisted Task
		if err := aiGet(tx, "tasks", task.ID, &persisted); err != nil {
			return err
		}
		if persisted.Revision != task.Revision || persisted.TargetBinding != task.TargetBinding {
			return ErrTaskChanged
		}
		var err error
		admitted, err = r.nativeTaskAdmittedTx(tx, persisted)
		return err
	})
	// The manager only enables retained readback after it has opened the
	// original offline writer. A running queue owns admission for native tasks.
	return !admitted || retained && r.budgetAdmission == nil, err
}

func originalReceiptReadbackPhase(task Task, executing, verifying string) bool {
	switch task.State {
	case executing, verifying:
		return true
	case "waiting_worker":
		return task.ResumeState == executing || task.ResumeState == verifying
	case "waiting_condition":
		return task.Wait != nil && task.Wait.ResumeState == verifying
	default:
		return false
	}
}

// ConfirmOriginalApplyReadback publishes final F3 evidence for the retained
// request. The caller obtains it from the authenticated original Store.
func (r *Repository) ConfirmOriginalApplyReadback(ctx context.Context, observation OriginalApplyObservation, proof model.AICompletedRepair) error {
	task, current, err := r.originalApplyReadback(ctx, observation.TaskID, observation.Revision, observation.RetainedSource)
	if err != nil {
		return err
	}
	if current == nil || *current != observation {
		return ErrTaskChanged
	}
	if !ApplyCompletionMatches(observation.Apply, proof) ||
		task.Receipt != nil && !sameOriginalApplyReceipt(*task.Receipt, proof.Receipt) {
		return ErrEvidenceIntegrity
	}
	task.Completed, task.Receipt = &proof, &proof.Receipt
	return r.saveOriginalReadback(ctx, task)
}

// ApplyCompletionMatches binds completion to the exact validated request.
func ApplyCompletionMatches(request model.AIApplyRequest, proof model.AICompletedRepair) bool {
	return applyReceiptMatches(request, proof.Receipt) && proof.FinalSnapshot != "" &&
		proof.InputHash == request.Expected.InputHash && proof.OutputHash == request.CandidateHash && repositoryHash(proof.ValidationHash)
}

func sameOriginalApplyReceipt(before, after model.AIApplyReceipt) bool {
	if !before.AcceptedAt.Equal(after.AcceptedAt) {
		return false
	}
	before.AcceptedAt = after.AcceptedAt
	return before == after
}

func (r *Repository) saveOriginalReadback(ctx context.Context, task Task) error {
	if task.Wait != nil {
		wait := *task.Wait
		wait.ResumedAt = time.Now().UTC()
		task.WaitHistory = append(task.WaitHistory, wait)
	}
	task.Wait, task.ResumeState, task.NextAt = nil, "", time.Time{}
	task.State, task.LastError = "completed", ""
	if task.CancellationRequested {
		task.State = "canceled"
	}
	_, err := r.SaveTask(ctx, task)
	return err
}
