package store

import (
	"context"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// AIJobNotDispatched reports journal evidence, not permission to mutate. The
// caller must still validate a fresh capture and use ordinary worker admission.
func (s *Store) AIJobNotDispatched(ctx context.Context, id model.JobID) (proven bool, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		current, er := jobTx(tx, id)
		if er != nil {
			return er
		}
		unplannedConflict := current.Job.State == model.StatusConflict && current.Job.Plan == "" && len(current.Job.OperationIDs) == 0 && len(current.Operations) == 0 && len(current.Results) == 0 && current.Desired == ""
		if current.Superseded || !unsentJob(current) && !unplannedConflict {
			return nil
		}
		entry, er := entryTx(tx, current.Job.EntryID)
		if er != nil {
			return er
		}
		if entry.FrozenBy != "" || entry.Generation != current.Job.Generation {
			return nil
		}
		proven = true
		if er = each[jobRecord](tx, "jobs", func(other jobRecord) error {
			if other.Job.EntryID == entry.ID && other.Job.ID != id && !other.Superseded && pending(other.Job.State) && !unsentJob(other) {
				proven = false
			}
			return nil
		}); er != nil {
			return er
		}
		return each[model.CreateOp](tx, "createops", func(op model.CreateOp) error {
			if op.JobID == id || op.EntryID == entry.ID && op.State != "finished" && op.State != "not_dispatched" {
				proven = false
			}
			return nil
		})
	})
	return
}
