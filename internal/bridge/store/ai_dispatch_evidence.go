package store

import (
	"context"
	"encoding/json"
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
	if current.Superseded {
		return false, nil
	}
	en, err := entryTx(tx, current.Job.EntryID)
	if err != nil {
		return false, err
	}
	if en.FrozenBy != "" || en.Generation != current.Job.Generation {
		return false, nil
	}
	unsent := len(current.Job.OperationIDs) == 0 && (unsentJob(current) || conflict)
	if !unsent && !aiRejectedOperationsTx(tx, current, en) {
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

// A journaled operation is not necessarily a dispatched operation: the trusted
// executor records its explicit guard rejection with the unchanged before
// snapshot. Every original step must have that evidence; one unknown or a
// successful prior step cannot be relabeled as never dispatched. Admission
// separately verifies snapshot bytes and codec postconditions before any write.
func aiRejectedOperationsTx(tx *bolt.Tx, record jobRecord, en model.Entry) bool {
	if en.Kind != model.KindDocx || len(record.Operations) == 0 || len(record.Job.OperationIDs) != len(record.Operations) || len(record.Results) != len(record.Operations) {
		return false
	}
	for i, op := range record.Operations {
		var result struct {
			NotDispatched bool             `json:"not_dispatched"`
			AfterSnapshot model.SnapshotID `json:"after_snapshot"`
		}
		var payload struct {
			BeforeSnapshot model.SnapshotID `json:"before_snapshot"`
		}
		if record.Job.OperationIDs[i] != op.ID || json.Unmarshal(record.Results[i], &result) != nil || !result.NotDispatched || result.AfterSnapshot == "" || json.Unmarshal(op.Payload, &payload) != nil || payload.BeforeSnapshot != result.AfterSnapshot {
			return false
		}
		var before snapshotRecord
		if get(tx, "snapshots", string(payload.BeforeSnapshot), &before) != nil || before.Snapshot.Token != en.Token || before.Snapshot.XML == "" || before.Snapshot.Bundle != record.Job.Bundle {
			return false
		}
	}
	return true
}
