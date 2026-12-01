package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

type retentionReferences struct {
	tasks  map[string]bool
	cycles map[string]bool
}

func (r *Repository) retentionReferencesTx(ctx context.Context, tx *bolt.Tx) (retentionReferences, error) {
	referenced := retentionReferences{tasks: map[string]bool{}, cycles: map[string]bool{}}
	if err := r.historicalTaskReferencesTx(ctx, tx, referenced); err != nil {
		return referenced, err
	}
	b := tx.Bucket([]byte("failure_intake"))
	if b == nil {
		return referenced, ErrEvidenceIntegrity
	}
	err := b.ForEach(func(_, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row FailureIntake
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if row.SchemaVersion != 1 {
			return ErrFailurePage
		}
		referenced.tasks[row.TaskID] = true
		return nil
	})
	if err != nil {
		return referenced, err
	}
	// Cycle-to-target provenance is required when old usage is adopted into
	// stable account owners. Expiring a task must not leave its counters opaque.
	b = tx.Bucket([]byte("budgets"))
	if b == nil {
		return referenced, ErrEvidenceIntegrity
	}
	if err = b.ForEach(func(key, value []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.HasPrefix(string(key), "cycle:") {
			referenced.cycles[strings.TrimPrefix(string(key), "cycle:")] = true
		} else if strings.HasPrefix(string(key), "entry-cycles:") {
			var cycles map[string]time.Time
			if err := json.Unmarshal(value, &cycles); err != nil {
				return err
			}
			for cycle := range cycles {
				referenced.cycles[cycle] = true
			}
		}
		return nil
	}); err != nil {
		return referenced, err
	}
	b = tx.Bucket([]byte("attempts"))
	if b == nil {
		return referenced, ErrEvidenceIntegrity
	}
	err = b.ForEach(func(_, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var a attempt
		if err := json.Unmarshal(raw, &a); err != nil {
			return err
		}
		referenced.cycles[a.Cycle] = true
		return nil
	})
	return referenced, err
}

// Prune expires unreferenced terminal diagnostics. Every task carrying original
// action or model evidence first hands its complete record to immutable storage.
// Slow archive I/O is outside the final write transaction; publication rechecks
// both the original row and fresh intake ownership in that transaction.
func (r *Repository) Prune(ctx context.Context, now time.Time) error {
	ctx, admission, err := r.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer admission()
	if err := ctx.Err(); err != nil {
		return err
	}
	type candidate struct {
		task              Task
		original, compact []byte
		keep              bool
	}
	var candidates []candidate
	err = r.view(ctx, func(tx *bolt.Tx) error {
		referenced, err := r.retentionReferencesTx(ctx, tx)
		if err != nil {
			return err
		}
		b := tx.Bucket([]byte("tasks"))
		if b == nil {
			return ErrEvidenceIntegrity
		}
		return b.ForEach(func(key, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var task Task
			if err := json.Unmarshal(raw, &task); err != nil {
				return err
			}
			if task.ID != string(key) {
				return ErrEvidenceIntegrity
			}
			if !terminal(task.State) || now.Sub(task.UpdatedAt) <= 7*24*time.Hour {
				return nil
			}
			// Leave unreached originals unchanged until their raw evidence has
			// an inventory owner. Verified new tasks use ordinary retention.
			if r.protection != nil && r.protection.chargeFence != nil {
				origin, err := r.nativeTaskOriginTx(tx, task.ID)
				if err != nil {
					return err
				}
				if origin != nativeTaskCreated {
					inventory := tx.Bucket([]byte(historicalTaskInventoryBucket))
					if inventory == nil || inventory.Get(key) == nil {
						return nil
					}
				}
			}
			keep := referenced.tasks[task.ID] || referenced.cycles[task.CycleID] || durableTaskEvidence(task)
			if keep && !needsTaskEvidenceArchive(task) {
				return nil
			}
			candidates = append(candidates, candidate{task: task, original: append([]byte(nil), raw...), keep: keep})
			return nil
		})
	})
	if err != nil {
		return err
	}
	for i := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := &candidates[i]
		if c.keep {
			c.compact, err = r.prepareTaskEvidence(ctx, c.original, c.task)
			if err != nil {
				return err
			}
		}
	}
	if len(candidates) == 0 {
		return ctx.Err()
	}
	return r.update(ctx, func(tx *bolt.Tx) error {
		referenced, err := r.retentionReferencesTx(ctx, tx)
		if err != nil {
			return err
		}
		b := tx.Bucket([]byte("tasks"))
		if b == nil {
			return ErrEvidenceIntegrity
		}
		remove := map[string]bool{}
		for _, c := range candidates {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !bytes.Equal(b.Get([]byte(c.task.ID)), c.original) {
				continue
			}
			if c.keep {
				if err := b.Put([]byte(c.task.ID), c.compact); err != nil {
					return err
				}
				continue
			}
			// An intake can acquire ownership while archive I/O is in flight. Its
			// task remains unchanged; a later pass can prepare that new handoff.
			if referenced.tasks[c.task.ID] || referenced.cycles[c.task.CycleID] {
				continue
			}
			if r.protection != nil && r.protection.chargeFence != nil {
				origin, err := r.nativeTaskOriginTx(tx, c.task.ID)
				if err != nil {
					return err
				}
				if origin != nativeTaskCreated {
					continue
				}
				if err := tx.Bucket([]byte(nativeTaskAdmissionBucket)).Delete([]byte(c.task.ID)); err != nil {
					return err
				}
			}
			if dispatches := tx.Bucket([]byte(retainedDispatchBucket)); dispatches != nil && dispatches.Bucket([]byte(c.task.ID)) != nil {
				if err := dispatches.DeleteBucket([]byte(c.task.ID)); err != nil {
					return err
				}
			}
			remove[c.task.ID] = true
			if err := tx.Bucket([]byte("due_tasks")).Delete([]byte(dueKey(c.task))); err != nil {
				return err
			}
			if err := tx.Bucket([]byte("task_order")).Delete([]byte(orderKey(c.task))); err != nil {
				return err
			}
		}
		var keys [][]byte
		index := tx.Bucket([]byte("task_keys"))
		if err := index.ForEach(func(key, value []byte) error {
			if remove[string(value)] {
				keys = append(keys, append([]byte(nil), key...))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, key := range keys {
			if err := index.Delete(key); err != nil {
				return err
			}
		}
		for id := range remove {
			if err := b.Delete([]byte(id)); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}
