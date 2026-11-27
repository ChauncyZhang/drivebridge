package store

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) AIJobNotDispatched(ctx context.Context, id model.JobID) (proven bool, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error { var er error; proven, er = aiJobNotDispatchedTx(tx, id); return er })
	return
}
func aiJobNotDispatchedTx(tx *bolt.Tx, id model.JobID) (bool, error) {
	current, err := jobTx(tx, id)
	if err != nil {
		return false, err
	}
	conflict := current.Job.State == model.StatusConflict && current.Job.Plan == "" && len(current.Job.OperationIDs) == 0 && len(current.Operations) == 0 && len(current.Results) == 0 && current.Desired == ""
	if current.Superseded || len(current.Job.OperationIDs) > 0 || !unsentJob(current) && !conflict {
		return false, nil
	}
	en, err := entryTx(tx, current.Job.EntryID)
	if err != nil {
		return false, err
	}
	if en.FrozenBy != "" || en.Generation != current.Job.Generation {
		return false, nil
	}
	proven := true
	if err = each[jobRecord](tx, "jobs", func(other jobRecord) error {
		if other.Job.EntryID == en.ID && other.Job.ID != id && !other.Superseded && pending(other.Job.State) && (!unsentJob(other) || len(other.Job.OperationIDs) > 0) {
			proven = false
		}
		return nil
	}); err != nil {
		return false, err
	}
	err = each[model.CreateOp](tx, "createops", func(op model.CreateOp) error {
		if op.JobID == id || op.EntryID == en.ID && op.State != "finished" && op.State != "not_dispatched" {
			proven = false
		}
		return nil
	})
	return proven, err
}
