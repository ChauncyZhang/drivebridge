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
	Store  RetainedStore `json:"store"`
	Digest string        `json:"digest"`
	Issued bool          `json:"issued,omitempty"`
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

func (r *Repository) retainedDispatchDigest(task Task, store RetainedStore, request string, issued bool) string {
	return hashJSON([]any{r.protection.chargeFence.Installation, r.protection.source, store, task.ID,
		task.CycleID, task.OwnerKey, task.EpisodeID, task.OriginalFailure, request, issued})
}

func (r *Repository) retainedDispatchTx(tx *bolt.Tx, task Task) (row retainedDispatch, present bool, err error) {
	id, digest, _ := retainedRequest(task)
	parent := tx.Bucket([]byte(retainedDispatchBucket))
	if id == "" || parent == nil || parent.Bucket([]byte(task.ID)) == nil {
		return row, false, nil
	}
	raw := parent.Bucket([]byte(task.ID)).Get([]byte(id))
	if raw == nil {
		return row, false, nil
	}
	if r.protection == nil || r.protection.chargeFence == nil || json.Unmarshal(raw, &row) != nil ||
		!repositoryUUID(row.Store.Source) || row.Digest != r.retainedDispatchDigest(task, row.Store, digest, row.Issued) {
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
	if r.retainedStore == nil || before.Apply != nil || before.Recovery != nil || (after.Apply == nil && after.Recovery == nil) {
		return nil
	}
	store := *r.retainedStore
	id, digest, expected := retainedRequest(after)
	fresh, ok := r.originalIntakeObservationTx(tx, before, store.Scope)
	if id == "" || !repositoryUUID(store.Source) || !ok || fresh.Target != before.Target ||
		now.Before(fresh.NotBefore) || now.Before(RetryAfterDeadline(fresh.Failure)) ||
		after.Capture == nil || after.Capture.Expected != expected ||
		after.CycleID != before.CycleID || (after.State != "executing" && after.State != "executing_recovery") {
		return model.ErrVersionChanged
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
	row := retainedDispatch{Store: store, Digest: r.retainedDispatchDigest(after, store, digest, false)}
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return b.Put([]byte(id), raw)
}

// IssueRetainedDispatch changes the durable phase to observation in the same
// transaction that consumes the first-send authority. It precedes worker IPC.
func (r *Repository) IssueRetainedDispatch(ctx context.Context, task Task, policy uint64, now time.Time) (out Task, err error) {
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
		fresh, ok := r.originalIntakeObservationTx(tx, old, row.Store.Scope)
		if !ok || fresh.Target != old.Target || now.Before(fresh.NotBefore) || now.Before(RetryAfterDeadline(fresh.Failure)) {
			return model.ErrVersionChanged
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
		row.Digest = r.retainedDispatchDigest(out, row.Store, digest, true)
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		if err := tx.Bucket([]byte(retainedDispatchBucket)).Bucket([]byte(task.ID)).Put([]byte(id), raw); err != nil {
			return err
		}
		if err := indexTaskTx(tx, out, &old); err != nil {
			return err
		}
		return aiPut(tx, "tasks", out.ID, out)
	})
	return
}
