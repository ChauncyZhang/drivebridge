package ai

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type retainedRecoveryNext struct {
	ReceiptHash string           `json:"receipt_hash"`
	Expected    model.AIExpected `json:"expected"`
	Kind        model.Kind       `json:"kind"`
	PlanKind    string           `json:"plan_kind"`
	NextAction  string           `json:"next_action,omitempty"`
}

// Persist the verified predecessor and the original worker's permitted next
// step together with the task transition. The request itself can be generated
// in a later planning phase without losing this original authority.
func (r *Repository) recordRetainedRecoveryNextTx(tx *bolt.Tx, before, after Task) error {
	progress := after.retainedProgress
	if before.State != "verifying_recovery" || before.Recovery == nil || before.CancellationRequested ||
		len(after.RecoveryHistory) != len(before.RecoveryHistory)+1 || len(after.Previous) != len(before.Previous)+1 || before.CycleID != after.CycleID ||
		progress.Capture == nil || after.Capture == nil || progress.Capture.Expected != after.Capture.Expected {
		return model.ErrVersionChanged
	}
	old := *before.Recovery
	last := after.RecoveryHistory[len(after.RecoveryHistory)-1]
	if !RecoveryReceiptMatches(old, last) || !retainedRecoveryEvidence(after.Previous[len(after.Previous)-1], last) ||
		!sameRetainedRecoveryTarget(last.Expected, progress.Capture.Expected) ||
		progress.NextAction != "" && (after.Recovery == nil || after.Recovery.ActionID == old.ActionID || after.Recovery.Action.DescriptorID != progress.NextAction) {
		return model.ErrVersionChanged
	}
	row, known, err := r.retainedDispatchTx(tx, before)
	if err != nil {
		return err
	}
	if !known || !row.Issued || row.Retired || row.Store != *r.retainedStore || row.RecoveryNext != nil {
		return model.ErrVersionChanged
	}
	row.RecoveryNext = &retainedRecoveryNext{ReceiptHash: hashJSON(last), Expected: progress.Capture.Expected, Kind: progress.Capture.Kind,
		PlanKind: progress.PlanKind, NextAction: progress.NextAction}
	return r.writeRetainedDispatchTx(tx.Bucket([]byte(retainedDispatchBucket)).Bucket([]byte(before.ID)), before, old.ActionID, row)
}

func sameRetainedRecoveryTarget(before, after model.AIExpected) bool {
	return before.Target == after.Target && before.Generation == after.Generation && before.IdentityDigest == after.IdentityDigest
}

func retainedProgressPermits(progress model.AIRecoveryProgress, action string) bool {
	if progress.Capture == nil {
		return false
	}
	switch progress.Capture.Failure.Outcome {
	case "dispatched_unconfirmed", "unknown":
		if progress.PlanKind != "recover" {
			return false
		}
		if action == "" {
			return true
		}
		for _, d := range RecoveryDescriptors(true) {
			if d.ID == action {
				return d.ReadOnly
			}
		}
		return false
	default:
		return true
	}
}

func retainedRecoveryEvidence(result model.AIActionResult, proof model.AICompletedRecovery) bool {
	return result.ActionID == proof.ActionID && result.Outcome == "completed" && len(result.EvidenceRefs) == 1 && result.EvidenceRefs[0] == proof.VerificationHash
}

func (r *Repository) retainedRecoveryNextTx(tx *bolt.Tx, task Task, store RetainedStore) (*retainedRecoveryNext, error) {
	if task.Capture == nil || len(task.RecoveryHistory) == 0 || task.CancellationRequested {
		return nil, nil
	}
	last := task.RecoveryHistory[len(task.RecoveryHistory)-1]
	row, known, err := r.retainedDispatchRowTx(tx, task, last.ActionID)
	if err != nil || !known || row.Store != store || row.RecoveryNext == nil {
		return nil, err
	}
	next := row.RecoveryNext
	if next.ReceiptHash != hashJSON(last) || !sameRetainedRecoveryTarget(last.Expected, next.Expected) ||
		next.Expected != task.Capture.Expected || next.Kind != task.Capture.Kind {
		return nil, nil
	}
	for _, action := range task.Previous {
		if retainedRecoveryEvidence(action, last) {
			return next, nil
		}
	}
	return nil, nil
}

func (r *Repository) verifyRetainedRecoveryNextTx(tx *bolt.Tx, task Task, store RetainedStore, progress *model.AIRecoveryProgress, now time.Time) error {
	next, err := r.retainedRecoveryNextTx(tx, task, store)
	if err != nil {
		return err
	}
	if next == nil || progress == nil || progress.Done || progress.Stale || now.Before(progress.RetryAt) || progress.Capture == nil ||
		progress.Capture.Expected != next.Expected || progress.Capture.Kind != next.Kind || progress.PlanKind != next.PlanKind ||
		progress.NextAction != next.NextAction || now.Before(RetryAfterDeadline(progress.Capture.Failure)) {
		return model.ErrVersionChanged
	}
	action := next.NextAction
	if task.Recovery != nil {
		action = task.Recovery.Action.DescriptorID
	}
	if !retainedProgressPermits(*progress, action) {
		return model.ErrVersionChanged
	}
	if task.Recovery != nil && (next.PlanKind != "recover" || next.NextAction != "" && task.Recovery.Action.DescriptorID != next.NextAction) ||
		task.Apply != nil && next.PlanKind != "merge" && next.PlanKind != "convert" {
		return model.ErrVersionChanged
	}
	return nil
}

func (r *Repository) VerifyRetainedRecoveryNext(ctx context.Context, task Task, progress model.AIRecoveryProgress, now time.Time) error {
	if r.retainedStore == nil || r.budgetAdmission == nil {
		return ErrRepositoryProtectionRequired
	}
	return r.view(ctx, func(tx *bolt.Tx) error {
		if progress.Done {
			next, err := r.retainedRecoveryNextTx(tx, task, *r.retainedStore)
			if err != nil {
				return err
			}
			if next == nil || progress.Stale || now.Before(progress.RetryAt) {
				return model.ErrVersionChanged
			}
			return nil
		}
		return r.verifyRetainedRecoveryNextTx(tx, task, *r.retainedStore, &progress, now)
	})
}
