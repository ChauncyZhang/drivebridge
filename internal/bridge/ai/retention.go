package ai

import (
	"context"
	"encoding/json"
	bolt "go.etcd.io/bbolt"
	"time"
)

// Prune removes only old terminal diagnostics without externally referenced
// repair/recovery evidence. Worker history, original bytes and bundle pins have
// their own owner; this repository cannot infer that those references expired.
func (r *Repository) Prune(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.db.Update(func(tx *bolt.Tx) error {
		remove := map[string]bool{}
		referenced := map[string]bool{}
		if err := tx.Bucket([]byte("failure_intake")).ForEach(func(_, raw []byte) error {
			var row FailureIntake
			if err := json.Unmarshal(raw, &row); err != nil {
				return err
			}
			if row.SchemaVersion != 1 {
				return ErrFailurePage
			}
			referenced[row.TaskID] = true
			return nil
		}); err != nil {
			return err
		}
		b := tx.Bucket([]byte("tasks"))
		if err := b.ForEach(func(k, v []byte) error {
			var t Task
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			if terminal(t.State) && now.Sub(t.UpdatedAt) > 7*24*time.Hour && (referenced[t.ID] || t.Receipt != nil || t.CompletedRecovery != nil || len(t.Rules) > 0) {
				t.Capture = nil
				t.Apply = nil
				if t.CompletedRecovery != nil {
					t.Recovery = nil
				}
				if t.Response != nil {
					t.Response.Patches = nil
					t.Response.Evidence = nil
				}
				if er := aiPut(tx, "tasks", t.ID, t); er != nil {
					return er
				}
			}
			if !referenced[t.ID] && terminal(t.State) && now.Sub(t.UpdatedAt) > 7*24*time.Hour && t.Receipt == nil && t.Recovery == nil && len(t.Rules) == 0 {
				remove[string(k)] = true
				if er := tx.Bucket([]byte("due_tasks")).Delete([]byte(dueKey(t))); er != nil {
					return er
				}
				if er := tx.Bucket([]byte("task_order")).Delete([]byte(orderKey(t))); er != nil {
					return er
				}
			}
			return nil
		}); err != nil {
			return err
		}
		var keys [][]byte
		index := tx.Bucket([]byte("task_keys"))
		if err := index.ForEach(func(k, v []byte) error {
			if remove[string(v)] {
				keys = append(keys, append([]byte(nil), k...))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range keys {
			if err := index.Delete(k); err != nil {
				return err
			}
		}
		for id := range remove {
			if err := b.Delete([]byte(id)); err != nil {
				return err
			}
		}
		return nil
	})
}
