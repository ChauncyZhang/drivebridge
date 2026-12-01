package ai

import (
	"context"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// OriginalEvaluationTask retrieves the existing intake episode without
// enqueueing, promoting, waking, or reserving another task.
func (r *Repository) OriginalEvaluationTask(ctx context.Context, scope FailureScope, expected model.AIFailure) (task *Task, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.checkFailureScope(scope); err != nil {
		return nil, err
	}
	owner, err := failureOwner(scope, expected)
	if err != nil {
		return nil, err
	}
	if expected.SchemaVersion != 1 || expected.Domain != "file" || expected.Target.Type != "file_entry" ||
		expected.Seq == 0 || expected.Generation == 0 || expected.EpisodeID == "" || expected.SourceBinding == "" || expected.EvidenceHash == "" {
		return nil, ErrFailurePage
	}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		var row FailureIntake
		if err := aiGet(tx, "failure_intake", failureIntakeKey(scope, owner, expected.EpisodeID), &row); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		if row.SchemaVersion != 1 || row.OwnerKey != owner || row.ScopeKey != scope.key() || row.TaskID == "" ||
			!sameEvaluationFailure(row.Failure, expected) {
			return ErrEvidenceIntegrity
		}
		var original Task
		if err := aiGet(tx, "tasks", row.TaskID, &original); err != nil {
			return err
		}
		if original.ID != row.TaskID || original.OwnerKey != owner || original.EpisodeID != expected.EpisodeID ||
			original.Target != expected.Target || original.CycleID != hashJSON([]string{owner, expected.EpisodeID}) ||
			original.OriginalFailure == nil || !sameEvaluationFailure(*original.OriginalFailure, expected) {
			return ErrEvidenceIntegrity
		}
		task = &original
		return nil
	})
	return task, err
}

func sameEvaluationFailure(actual, expected model.AIFailure) bool {
	// Removal republishes the same last evidence at a higher sequence.
	return actual.SchemaVersion == expected.SchemaVersion && actual.Domain == expected.Domain &&
		actual.Target == expected.Target && actual.Generation == expected.Generation && actual.EpisodeID == expected.EpisodeID &&
		actual.SourceBinding == expected.SourceBinding && actual.EvidenceHash == expected.EvidenceHash
}
