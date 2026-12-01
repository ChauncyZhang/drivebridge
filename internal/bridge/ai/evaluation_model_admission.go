package ai

import (
	"encoding/json"
	"errors"
	"time"

	bolt "go.etcd.io/bbolt"
)

var errEvaluationModelPriority = errors.New("production work is ready before evaluation model admission")

type evaluationChargeKey struct{}

type evaluationChargeTask struct {
	ID       string `json:"task_id"`
	Revision uint64 `json:"task_revision"`
}

func evaluationModelPhase(state string) bool {
	switch state {
	case "diagnosing", "planning", "recovering":
		return true
	}
	return false
}

// Observe intake and reserve the next model attempt in the same transaction.
// No model attempt can be charged after a ready production task is observed.
func (r *Repository) checkEvaluationModelAdmissionTx(tx *bolt.Tx, expected evaluationChargeTask, now time.Time) error {
	var evaluation Task
	if err := aiGet(tx, "tasks", expected.ID, &evaluation); err != nil {
		return err
	}
	if evaluation.Revision != expected.Revision || !evaluationTask(evaluation) || evaluation.CancellationRequested ||
		!evaluationModelPhase(evaluation.State) {
		return ErrTaskChanged
	}
	return tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
		var pending Task
		if err := json.Unmarshal(raw, &pending); err != nil {
			return err
		}
		if pending.Target.MountID != evaluation.Target.MountID || pending.Target.ProfileID != evaluation.Target.ProfileID ||
			evaluationTask(pending) || pending.CancellationRequested || pending.NextAt.After(now) {
			return nil
		}
		switch pending.State {
		case "waiting_slot":
			if pending.OwnerKey == "" || pending.OriginalFailure == nil || pending.OriginalFailure.NotBefore.After(now) {
				return nil
			}
		case "queued", "diagnosing", "planning", "recovering", "validating", "executing", "executing_recovery":
		default:
			return nil
		}
		if r.protection != nil && !r.protection.boundTarget(pending.Target) {
			return nil
		}
		admitted, err := r.nativeTaskAdmittedTx(tx, pending)
		if err == nil && admitted {
			return errEvaluationModelPriority
		}
		return err
	})
}
