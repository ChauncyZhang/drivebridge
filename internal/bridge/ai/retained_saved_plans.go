package ai

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type OriginalSavedPlans struct {
	source string
	rows   []originalSavedPlan
}

type originalSavedPlan struct {
	id, rawHash, archive string
	scope                FailureScope
}

// PrepareOriginalSavedPlans preserves the old evidence before any local queue
// publication. Archive I/O stays outside the writer and settings locks. Only
// repositories with coordinated original charges can prepare this handoff.
func (r *Repository) PrepareOriginalSavedPlans(ctx context.Context, scopes []FailureScope) (out OriginalSavedPlans, err error) {
	if r.protection == nil || r.protection.chargeFence == nil || r.budgetAdmission == nil {
		return out, nil
	}
	out.source = r.protection.source
	if len(scopes) == 0 {
		return out, nil
	}
	byMount := make(map[model.MountID]FailureScope, len(scopes))
	for _, scope := range scopes {
		if err := r.checkFailureScope(scope); err != nil {
			return out, err
		}
		byMount[scope.MountID] = scope
	}
	type candidate struct {
		task  Task
		scope FailureScope
		raw   []byte
	}
	var candidates []candidate
	now := time.Now().UTC()
	err = r.view(ctx, func(tx *bolt.Tx) error {
		tasks := tx.Bucket([]byte("tasks")).Cursor()
		retainedBytes := 0
		for key, raw := tasks.First(); key != nil && len(candidates) < 25 && retainedBytes < historicalTaskScanPageBytes; key, raw = tasks.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			origin, err := r.nativeTaskOriginTx(tx, string(key))
			if err != nil {
				return err
			}
			if origin != "" {
				continue
			}
			var task Task
			if json.Unmarshal(raw, &task) != nil || task.ID != string(key) {
				return ErrEvidenceIntegrity
			}
			scope, seen := byMount[task.Target.MountID]
			if !seen || !r.originalSavedPlanReadyTx(tx, task, scope, now) {
				continue
			}
			if len(candidates) != 0 && len(raw) > historicalTaskScanPageBytes-retainedBytes {
				break
			}
			candidates = append(candidates, candidate{task: task, scope: scope, raw: append([]byte(nil), raw...)})
			retainedBytes += len(raw)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	for _, candidate := range candidates {
		if candidate.task.TargetBinding != "" {
			if err := r.loadTargetBinding(ctx, &candidate.task); err != nil {
				return OriginalSavedPlans{}, err
			}
		}
		archive, err := r.archiveTaskEvidence(ctx, candidate.raw, candidate.task)
		if err != nil {
			return OriginalSavedPlans{}, err
		}
		out.rows = append(out.rows, originalSavedPlan{id: candidate.task.ID, rawHash: hashBytes(candidate.raw), archive: archive, scope: candidate.scope})
	}
	return out, nil
}

func (r *Repository) originalSavedPlanReadyTx(tx *bolt.Tx, task Task, scope FailureScope, now time.Time) bool {
	if task.CancellationRequested || task.NextAt.After(now) || task.Revision == ^uint64(0) || task.Wait != nil ||
		task.CycleID != hashJSON([]string{task.OwnerKey, task.EpisodeID}) ||
		task.Apply != nil || task.Recovery != nil || task.Receipt != nil || task.Completed != nil || task.CompletedRecovery != nil ||
		task.RecoveryCompletion != nil || task.Resolution != nil || task.RuleResolution != nil ||
		len(task.Previous) > 0 || len(task.RecoveryHistory) > 0 || len(task.Rules) > 0 ||
		(task.Capture == nil && task.Response == nil && task.ValidationFeedback == nil) {
		return false
	}
	phase := task.State
	if phase == "waiting_worker" {
		phase = task.ResumeState
	}
	switch phase {
	case "queued", "waiting_slot", "diagnosing", "planning", "recovering", "validating":
		return r.retainedOriginalIntakeReadyTx(tx, task, scope, now)
	}
	return false
}

// RequeueOriginalSavedPlans compares the original bytes and current intake in
// the same transaction as the archive handoff. An interrupted handoff stays
// safely parked in waiting_slot until the normal capacity check admits it.
func (r *Repository) RequeueOriginalSavedPlans(ctx context.Context, prepared OriginalSavedPlans, scopes []FailureScope) error {
	if len(prepared.rows) == 0 {
		return nil
	}
	if r.protection == nil || r.protection.chargeFence == nil || r.budgetAdmission == nil {
		return ErrRepositoryProtectionRequired
	}
	if prepared.source != r.protection.source {
		return ErrEvidenceIntegrity
	}
	observed := make(map[FailureScope]bool, len(scopes))
	for _, scope := range scopes {
		observed[scope] = true
	}
	return r.update(ctx, func(tx *bolt.Tx) error {
		tasks := tx.Bucket([]byte("tasks"))
		now := time.Now().UTC()
		for _, row := range prepared.rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			raw := tasks.Get([]byte(row.id))
			if !observed[row.scope] || hashBytes(raw) != row.rawHash {
				continue
			}
			var current Task
			if json.Unmarshal(raw, &current) != nil || current.ID != row.id {
				return ErrEvidenceIntegrity
			}
			if !r.originalSavedPlanReadyTx(tx, current, row.scope, now) {
				continue
			}
			admitted, err := r.nativeTaskAdmittedTx(tx, current)
			if err != nil {
				return err
			}
			if admitted {
				continue
			}
			previous := current
			current.State, current.ResumeState, current.Summary, current.LastError = "waiting_slot", "", "", ""
			current.Capture, current.Response, current.ValidationFeedback = nil, nil, nil
			current.EvidenceArchive, current.NextAt, current.UpdatedAt = row.archive, now, now
			current.Revision++
			if err := indexTaskTx(tx, current, &previous); err != nil {
				return err
			}
			if err := aiPut(tx, "tasks", current.ID, current); err != nil {
				return err
			}
		}
		return nil
	})
}
