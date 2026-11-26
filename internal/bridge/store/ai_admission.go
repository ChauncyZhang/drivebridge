package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) SetAIPolicy(ctx context.Context, revision uint64, enabled bool) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		var gate struct {
			Revision uint64
			Enabled  bool
		}
		err := get(tx, "meta", "ai_policy", &gate)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if gate.Revision > revision {
			return model.ErrVersionChanged
		}
		gate.Revision = revision
		gate.Enabled = enabled
		return put(tx, "meta", "ai_policy", gate)
	})
}
func (s *Store) StageAI(ctx context.Context, req model.AIStageRequest) (receipt model.AIApplyReceipt, err error) {
	apply := req.Apply
	if !canonicalUUID(apply.RequestID) || !canonicalUUID(apply.ValidationID) {
		return receipt, ErrIntegrity
	}
	if req.Remote.ID == "" || req.Bundle != apply.Expected.Bundle {
		return receipt, ErrIntegrity
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		if tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+apply.RequestID)) != nil {
			return model.ErrVersionChanged
		}
		if er := get(tx, "ai_receipts", apply.RequestID, &receipt); er == nil {
			if receipt.CandidateHash != apply.CandidateHash || receipt.EntryID != apply.Expected.Target.EntryID {
				return model.ErrVersionChanged
			}
			return nil
		} else if !errors.Is(er, ErrNotFound) {
			return er
		}
		var gate struct {
			Revision uint64
			Enabled  bool
		}
		if er := get(tx, "meta", "ai_policy", &gate); er != nil {
			return er
		}
		if !gate.Enabled || gate.Revision != apply.Expected.PolicyRevision {
			return model.ErrVersionChanged
		}
		var validation model.AIValidation
		if er := get(tx, "ai_validations", apply.ValidationID, &validation); er != nil {
			return er
		}
		if !validation.Valid || !validation.ExpiresAt.After(time.Now()) || validation.Expected != apply.Expected || validation.CandidateHash != apply.CandidateHash || string(validation.Desired) != apply.CandidateHash {
			return model.ErrVersionChanged
		}
		current, er := entryTx(tx, apply.Expected.Target.EntryID)
		if er != nil {
			return er
		}
		original := current
		if current.MountID != apply.Expected.Target.MountID || s.scope.IdentityHash != apply.Expected.IdentityDigest {
			return model.ErrIdentityChanged
		}
		if current.Generation != apply.Expected.Generation {
			return model.ErrGenerationChanged
		}
		if current.FrozenBy != "" {
			return ErrFrozen
		}
		if inflight(tx, current.ID, "") {
			return model.ErrUnknownResult
		}
		if apply.Expected.Target.JobID != "" {
			old, er := jobTx(tx, apply.Expected.Target.JobID)
			if er != nil {
				return er
			}
			if old.Superseded || old.Job.EntryID != current.ID || old.Job.Generation != current.Generation {
				return model.ErrVersionChanged
			}
		}
		var conflict model.Conflict
		if apply.Expected.Target.ConflictID != "" {
			if er = get(tx, "conflicts", string(apply.Expected.Target.ConflictID), &conflict); er != nil {
				return er
			}
			if conflict.Resolved || conflict.EntryID != current.ID || conflict.Generation != current.Generation || string(conflict.Draft) != apply.Expected.DraftHash || conflict.Reason == model.ConflictRemoteDeleted || conflict.Reason == model.ConflictLocalDeletePending {
				return model.ErrVersionChanged
			}
		} else if apply.Expected.DraftHash != "" {
			return model.ErrVersionChanged
		}
		if req.Remote.Token != current.Token || req.Remote.ConflictVersion() != apply.Expected.RemoteRevision || req.Remote.ContentBlob() == "" {
			return model.ErrVersionChanged
		}
		if current.Kind != model.KindDocx && !model.IsMarkdownFile(current) {
			return model.ErrUnsupportedContent
		}
		if er = s.saveSnapshot(tx, req.Remote); er != nil {
			return er
		}
		current.LocalCheckpoint = req.Remote.ContentBlob()
		current.RemoteCheckpoint = req.Remote.ID
		if er = saveEntry(tx, current); er != nil {
			return er
		}
		if er = supersedeQueued(tx, current.ID); er != nil {
			return er
		}
		_, job, er := s.stageBlob(tx, current.ID, &apply.Expected.Generation, validation.Desired)
		if er != nil {
			return er
		}
		job.Bundle = req.Bundle
		if er = s.pinAIBundleTx(tx, "job:"+string(job.ID), job.Bundle); er != nil {
			return er
		}
		r, er := jobTx(tx, job.ID)
		if er != nil {
			return er
		}
		r.Job = job
		r.HumanResolution = false
		r.ResolutionOrigin = "ai"
		if validation.UndoOf != "" {
			r.ResolutionOrigin = "ai_undo"
		}
		r.PolicyRevision = apply.Expected.PolicyRevision
		r.DecisionHash = validation.DecisionHash
		if er = saveJob(tx, r); er != nil {
			return er
		}
		if conflict.ID != "" {
			conflict.Resolved = true
			if er = put(tx, "conflicts", string(conflict.ID), conflict); er != nil {
				return er
			}
		}
		if er = put(tx, "recovery", "ai:"+apply.RequestID, recoveryRecord{JobID: job.ID, SnapshotID: original.RemoteCheckpoint, Entries: []model.Entry{original}}); er != nil {
			return er
		}
		receipt = model.AIApplyReceipt{OriginalRequestID: validation.UndoOf, ValidationID: apply.ValidationID, RequestID: apply.RequestID, CandidateHash: apply.CandidateHash, EntryID: current.ID, JobID: job.ID, Generation: job.Generation, Origin: r.ResolutionOrigin, AcceptedAt: time.Now().UTC()}
		if er = put(tx, "meta", "ai_job_request:"+string(job.ID), apply.RequestID); er != nil {
			return er
		}
		if er = put(tx, "ai_receipts", apply.RequestID, receipt); er != nil {
			return er
		}
		trace := model.AIHistoryTrace{RequestID: receipt.RequestID, Origin: receipt.Origin, JobID: job.ID, UndoOf: validation.UndoOf, ValidationID: validation.ID, DecisionHash: validation.DecisionHash, LossHash: validation.LossHash, Original: original.Local, Candidate: validation.Desired, Bundle: req.Bundle}
		if er = put(tx, "meta", fmt.Sprintf("ai_trace:%s:%d", current.ID, job.Generation), trace); er != nil {
			return er
		}
		return captureHistoryTx(tx, current.ID, nil)
	})
	return
}

func (s *Store) CancelAIRequest(ctx context.Context, id string) error {
	if !canonicalUUID(id) {
		return ErrIntegrity
	}
	return s.update(ctx, func(tx *bolt.Tx) error { return tx.Bucket([]byte("meta")).Put([]byte("ai_canceled:"+id), []byte("1")) })
}
func (s *Store) AIJobRequest(ctx context.Context, id model.JobID) (requestID string, canceled bool, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		er := get(tx, "meta", "ai_job_request:"+string(id), &requestID)
		if errors.Is(er, ErrNotFound) {
			return nil
		}
		if er != nil {
			return er
		}
		canceled = tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+requestID)) != nil
		return nil
	})
	return
}

func (s *Store) AIOriginal(ctx context.Context, id string) (out model.Entry, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var r recoveryRecord
		if err := get(tx, "recovery", "ai:"+id, &r); err != nil {
			return err
		}
		if len(r.Entries) != 1 {
			return ErrIntegrity
		}
		out = r.Entries[0]
		return nil
	})
	return
}
