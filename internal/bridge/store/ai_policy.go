package store

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// ReauthorizeAIJob records a fresh policy admission for the same previously
// validated bytes. It never changes content, generation, operations or origin.
func (s *Store) ReauthorizeAIJob(ctx context.Context, expected model.AIExpected, actionID string) error {
	return s.update(ctx, func(tx *bolt.Tx) error { return reauthorizeAIJobTx(tx, expected, actionID) })
}

func reauthorizeAIJobTx(tx *bolt.Tx, expected model.AIExpected, actionID string) error {
	r, err := jobTx(tx, expected.Target.JobID)
	if err != nil {
		return err
	}
	if r.ResolutionOrigin != "ai" && r.ResolutionOrigin != "ai_undo" {
		return nil
	}
	if r.Superseded || r.LocalReceipt || r.Job.Generation != expected.Generation || r.Job.EntryID != expected.Target.EntryID {
		return model.ErrVersionChanged
	}
	entry, err := entryTx(tx, r.Job.EntryID)
	if err != nil {
		return err
	}
	if entry.Generation != expected.Generation || entry.Local != r.Job.Local || entry.FrozenBy != "" {
		return model.ErrVersionChanged
	}
	var request string
	if err = get(tx, "meta", "ai_job_request:"+string(r.Job.ID), &request); err != nil {
		return err
	}
	if tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+request)) != nil {
		return model.ErrVersionChanged
	}
	var receipt model.AIApplyReceipt
	if err = get(tx, "ai_receipts", request, &receipt); err != nil {
		return err
	}
	if receipt.CandidateHash != string(r.Job.Local) {
		return ErrIntegrity
	}
	var validation model.AIValidation
	if err = get(tx, "ai_validations", receipt.ValidationID, &validation); err != nil {
		return err
	}
	if !validation.Valid || validation.Desired != r.Job.Local {
		return ErrIntegrity
	}
	for i := range r.Operations {
		if _, ok := r.Results[i]; !ok {
			return model.ErrUnknownResult
		}
	}
	if r.PolicyRevision > expected.PolicyRevision {
		return model.ErrVersionChanged
	}
	r.PolicyRevision = expected.PolicyRevision
	if err = put(tx, "meta", "ai_reauthorization:"+string(r.Job.ID), actionID); err != nil {
		return err
	}
	return saveJob(tx, r)
}
