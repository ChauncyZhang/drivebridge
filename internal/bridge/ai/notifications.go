package ai

import (
	"context"
	"errors"
	"time"

	bolt "go.etcd.io/bbolt"
)

func (r *Repository) ClaimNotification(ctx context.Context, cycle, reason string) (claimed bool, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		claimed, err = claimNotificationTx(tx, cycle, reason)
		return err
	})
	return
}

// ClaimTaskNotification is tied to the task version committed by the runner.
// Superseded waits and tasks from a previous account cannot consume the claim.
func (r *Repository) ClaimTaskNotification(ctx context.Context, task Task, scope FailureScope, subject, reason string) (claimed bool, err error) {
	if task.ID == "" || task.Revision == 0 || scope.IdentityHash == "" || scope.ProfileID == "" || scope.MountID != task.Target.MountID ||
		task.Target.ProfileID != "" && task.Target.ProfileID != scope.ProfileID {
		return false, nil
	}
	if task.TargetBinding != "" {
		binding := task.targetBinding
		if binding == nil || binding.artifact != task.TargetBinding || binding.taskID != task.ID || binding.cycleID != task.CycleID ||
			binding.Owner.ProfileID != scope.ProfileID || binding.Owner.IdentityHash != scope.IdentityHash || binding.Owner.MountID != scope.MountID {
			return false, nil
		}
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		var current Task
		if err := aiGet(tx, "tasks", task.ID, &current); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		if current.CancellationRequested || current.Revision != task.Revision || current.State != task.State || current.Target != task.Target ||
			current.TargetBinding != task.TargetBinding || current.LastError != task.LastError ||
			(current.Wait == nil) != (task.Wait == nil) || current.Wait != nil && current.Wait.Reason != task.Wait.Reason {
			return nil
		}
		if current.OwnerKey != "" {
			_, found := currentTaskFailure(tx, current, scope)
			if !found || current.State == "waiting_condition" && !waitBelongsToTask(current) {
				return nil
			}
		}
		claimed, err = claimNotificationTx(tx, subject, reason)
		return err
	})
	return
}

func claimNotificationTx(tx *bolt.Tx, subject, reason string) (bool, error) {
	key := hashJSON([]string{subject, reason})
	if tx.Bucket([]byte("notifications")).Get([]byte(key)) != nil {
		return false, nil
	}
	err := aiPut(tx, "notifications", key, time.Now().UTC())
	return err == nil, err
}
