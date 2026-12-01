package ai

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const retainedDispatchBucket = "retained_dispatch_v1"

// RetainedStore is supplied by the manager after authenticating the original
// Store producer. A current configuration path cannot provide this lineage.
type RetainedStore struct {
	Scope  FailureScope
	Source string
}

type RetainedWork struct {
	Store  RetainedStore
	Active bool
}

type retainedDispatch struct {
	Store         RetainedStore         `json:"store"`
	RequestDigest string                `json:"request_digest"`
	Digest        string                `json:"digest"`
	Issued        bool                  `json:"issued,omitempty"`
	Retired       bool                  `json:"retired,omitempty"`
	RecoveryNext  *retainedRecoveryNext `json:"recovery_next,omitempty"`
}

func (r *Repository) WithRetainedStore(store RetainedStore) *Repository {
	copy := *r
	copy.retainedStore = &store
	return &copy
}

func retainedRequest(task Task) (string, string, model.AIExpected) {
	if task.Apply != nil && task.Recovery == nil && repositoryUUID(task.Apply.RequestID) {
		return task.Apply.RequestID, hashJSON(task.Apply), task.Apply.Expected
	}
	if task.Recovery != nil && task.Apply == nil && repositoryUUID(task.Recovery.ActionID) &&
		task.Recovery.ActionHash == task.Recovery.Digest() {
		return task.Recovery.ActionID, hashJSON(task.Recovery), task.Recovery.Expected
	}
	return "", "", model.AIExpected{}
}

func (r *Repository) retainedDispatchDigest(task Task, requestID string, row retainedDispatch) string {
	digest := hashJSON([]any{r.protection.chargeFence.Installation, r.protection.source, row.Store, task.ID,
		task.CycleID, task.OwnerKey, task.EpisodeID, task.OriginalFailure, requestID, row.RequestDigest, row.Issued, row.Retired})
	if row.RecoveryNext != nil {
		return hashJSON([]any{digest, row.RecoveryNext})
	}
	return digest
}

func (r *Repository) retainedDispatchTx(tx *bolt.Tx, task Task) (row retainedDispatch, present bool, err error) {
	id, digest, _ := retainedRequest(task)
	row, present, err = r.retainedDispatchRowTx(tx, task, id)
	if err == nil && present && row.RequestDigest != digest {
		return retainedDispatch{}, false, ErrEvidenceIntegrity
	}
	return
}

func (r *Repository) retainedDispatchRowTx(tx *bolt.Tx, task Task, id string) (row retainedDispatch, present bool, err error) {
	parent := tx.Bucket([]byte(retainedDispatchBucket))
	if id == "" || parent == nil || parent.Bucket([]byte(task.ID)) == nil {
		return row, false, nil
	}
	raw := parent.Bucket([]byte(task.ID)).Get([]byte(id))
	if raw == nil {
		return row, false, nil
	}
	if r.protection == nil || r.protection.chargeFence == nil || json.Unmarshal(raw, &row) != nil ||
		!repositoryUUID(row.Store.Source) || !repositoryHash(row.RequestDigest) || row.Retired && !row.Issued ||
		row.RecoveryNext != nil && (!row.Issued || row.Retired) ||
		row.Digest != r.retainedDispatchDigest(task, id, row) {
		return retainedDispatch{}, false, ErrEvidenceIntegrity
	}
	return row, true, nil
}

func (r *Repository) RetainedIssuedRequest(ctx context.Context, task Task) (id string, err error) {
	err = r.view(ctx, func(tx *bolt.Tx) error {
		var current Task
		if err := aiGet(tx, "tasks", task.ID, &current); err != nil {
			return err
		}
		if current.Revision != task.Revision {
			return model.ErrVersionChanged
		}
		row, present, err := r.retainedDispatchTx(tx, current)
		if err == nil && present && row.Issued {
			id, _, _ = retainedRequest(current)
		}
		return err
	})
	return
}

func (r *Repository) recordRetainedDispatchTx(tx *bolt.Tx, before, after Task, now time.Time) error {
	if r.retainedStore == nil {
		return nil
	}
	if after.retainedProgress != nil {
		if err := r.recordRetainedRecoveryNextTx(tx, before, after); err != nil {
			return err
		}
	}
	retiredRecovery := false
	if len(after.Previous) == len(before.Previous)+1 {
		last := after.Previous[len(after.Previous)-1]
		switch {
		case last.Outcome == "retired_unaccepted" && before.Apply != nil && after.Apply == nil && after.State == "validating":
			if before.State != "verifying" {
				return model.ErrVersionChanged
			}
			return r.retireRetainedDispatchTx(tx, before, last)
		case last.Outcome == retiredUnacceptedRecovery:
			if before.State != "verifying_recovery" || after.State != "executing_recovery" ||
				before.Recovery == nil || after.Recovery == nil || before.Recovery.ActionID == after.Recovery.ActionID ||
				before.CancellationRequested || after.CancellationRequested ||
				hashJSON(before.RecoveryHistory) != hashJSON(after.RecoveryHistory) {
				return model.ErrVersionChanged
			}
			replacement := *after.Recovery
			replacement.ActionID = before.Recovery.ActionID
			if replacement != *before.Recovery {
				return model.ErrVersionChanged
			}
			if err := r.retireRetainedDispatchTx(tx, before, last); err != nil {
				return err
			}
			retiredRecovery = true
		}
	}
	if (before.Apply != nil || before.Recovery != nil) && after.retainedProgress == nil && !retiredRecovery || after.Apply == nil && after.Recovery == nil {
		return nil
	}
	store := *r.retainedStore
	id, digest, expected := retainedRequest(after)
	if id == "" || !repositoryUUID(store.Source) || after.Capture == nil || after.Capture.Expected != expected ||
		after.CycleID != before.CycleID || (after.State != "executing" && after.State != "executing_recovery") {
		return model.ErrVersionChanged
	}
	if len(after.RecoveryHistory) > 0 {
		next, err := r.retainedRecoveryNextTx(tx, after, store)
		if err != nil {
			return err
		}
		if next == nil {
			return model.ErrVersionChanged
		}
	} else {
		fresh, ok := r.originalIntakeObservationTx(tx, before, store.Scope)
		if !ok || fresh.Target != before.Target || now.Before(fresh.NotBefore) || now.Before(RetryAfterDeadline(fresh.Failure)) {
			return model.ErrVersionChanged
		}
	}
	parent, err := tx.CreateBucketIfNotExists([]byte(retainedDispatchBucket))
	if err != nil {
		return err
	}
	b, err := parent.CreateBucketIfNotExists([]byte(after.ID))
	if err != nil {
		return err
	}
	if b.Get([]byte(id)) != nil {
		return ErrEvidenceIntegrity
	}
	return r.writeRetainedDispatchTx(b, after, id, retainedDispatch{Store: store, RequestDigest: digest})
}

func (r *Repository) retireRetainedDispatchTx(tx *bolt.Tx, task Task, result model.AIActionResult) error {
	id, digest, _ := retainedRequest(task)
	row, present, err := r.retainedDispatchTx(tx, task)
	if err != nil {
		return err
	}
	if id == "" || id != result.ActionID || len(result.EvidenceRefs) != 1 || result.EvidenceRefs[0] != digest ||
		!present || !row.Issued || row.Retired || row.RecoveryNext != nil || row.Store != *r.retainedStore {
		return model.ErrVersionChanged
	}
	row.Retired = true
	return r.writeRetainedDispatchTx(tx.Bucket([]byte(retainedDispatchBucket)).Bucket([]byte(task.ID)), task, id, row)
}

func (r *Repository) writeRetainedDispatchTx(b *bolt.Bucket, task Task, id string, row retainedDispatch) error {
	row.Digest = r.retainedDispatchDigest(task, id, row)
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return b.Put([]byte(id), raw)
}

func (r *Repository) hasRetiredApplyProofTx(tx *bolt.Tx, task Task, store RetainedStore) (bool, error) {
	if len(task.RecoveryHistory) > 0 || len(task.Previous) == 0 {
		return false, nil
	}
	last := task.Previous[len(task.Previous)-1]
	if !retiredApplyEvidence(last) {
		return false, nil
	}
	row, present, err := r.retainedDispatchRowTx(tx, task, last.ActionID)
	return present && row.Retired && row.Store == store, err
}

func retiredApplyEvidence(result model.AIActionResult) bool {
	return result.Outcome == "retired_unaccepted" && len(result.EvidenceRefs) == 1 && repositoryHash(result.EvidenceRefs[0])
}

// IssueRetainedDispatch changes the durable phase to observation in the same
// transaction that consumes the first-send authority. It precedes worker IPC.
func (r *Repository) IssueRetainedDispatch(ctx context.Context, task Task, policy uint64, now time.Time, progress *model.AIRecoveryProgress) (out Task, err error) {
	if r.retainedStore == nil || r.budgetAdmission == nil {
		return out, ErrRepositoryProtectionRequired
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		var old Task
		if err := aiGet(tx, "tasks", task.ID, &old); err != nil {
			return err
		}
		id, digest, expected := retainedRequest(old)
		_, want, _ := retainedRequest(task)
		row, present, err := r.retainedDispatchTx(tx, old)
		if err != nil {
			return err
		}
		if id == "" || digest != want || old.Revision != task.Revision || old.CancellationRequested || !present || row.Issued ||
			row.Store != *r.retainedStore || expected.PolicyRevision != policy {
			return model.ErrVersionChanged
		}
		if len(old.RecoveryHistory) > 0 {
			if err := r.verifyRetainedRecoveryNextTx(tx, old, row.Store, progress, now); err != nil {
				return err
			}
		} else {
			fresh, ok := r.originalIntakeObservationTx(tx, old, row.Store.Scope)
			if !ok || fresh.Target != old.Target || now.Before(fresh.NotBefore) || now.Before(RetryAfterDeadline(fresh.Failure)) {
				return model.ErrVersionChanged
			}
		}
		out = old
		switch old.State {
		case "executing":
			out.State = "verifying"
		case "executing_recovery":
			out.State, out.VerifyUntil = "verifying_recovery", now.Add(5*time.Minute)
		default:
			return model.ErrVersionChanged
		}
		out.LastError, out.NextAt = "awaiting_readback", now.UTC()
		out.Revision++
		out.UpdatedAt = now.UTC()
		row.Issued = true
		if err := r.writeRetainedDispatchTx(tx.Bucket([]byte(retainedDispatchBucket)).Bucket([]byte(task.ID)), out, id, row); err != nil {
			return err
		}
		if err := indexTaskTx(tx, out, &old); err != nil {
			return err
		}
		return aiPut(tx, "tasks", out.ID, out)
	})
	return
}
