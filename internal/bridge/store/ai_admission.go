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
	if req.Bundle != apply.Expected.Bundle {
		return receipt, ErrIntegrity
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		if tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+apply.RequestID)) != nil {
			return model.ErrVersionChanged
		}
		if prior, er := aiReceiptForApplyTx(tx, apply); er == nil {
			receipt = prior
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
		if conflict.ID != "" && (conflict.DraftEdited || conflict.Draft != "" && conflict.Draft != conflict.Local) != apply.Expected.DraftEdited {
			return model.ErrVersionChanged
		}
		preCreate := validation.Phase == "pre_create"
		if preCreate {
			if current.Kind != model.KindDocx || current.Token != "" || current.RemoteCheckpoint != "" || req.Remote.ID != "" || apply.Expected.Target.JobID == "" || apply.Expected.RemoteRevision != "" {
				return model.ErrVersionChanged
			}
			old, er := jobTx(tx, apply.Expected.Target.JobID)
			if er != nil {
				return er
			}
			if old.Job.Plan != "" || len(old.Operations) > 0 {
				return model.ErrUnknownResult
			}
			hasCreate := false
			if er = each[model.CreateOp](tx, "createops", func(op model.CreateOp) error {
				if op.JobID == old.Job.ID {
					hasCreate = true
				}
				return nil
			}); er != nil {
				return er
			}
			if hasCreate {
				return model.ErrUnknownResult
			}
		} else {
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
		}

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
		trace := model.AIHistoryTrace{Losses: validation.Losses, RequestID: receipt.RequestID, Origin: receipt.Origin, JobID: job.ID, UndoOf: validation.UndoOf, ValidationID: validation.ID, DecisionHash: validation.DecisionHash, LossHash: validation.LossHash, Original: aiOriginalInput(original, validation), Candidate: validation.Desired, Bundle: req.Bundle}
		if er = put(tx, "meta", fmt.Sprintf("ai_trace:%s:%d", current.ID, job.Generation), trace); er != nil {
			return er
		}
		return captureHistoryTx(tx, current.ID, nil)
	})
	return
}

// RetireUnacceptedAIApply proves absence and fences that request against
// later acceptance in the same Store transaction used by StageAI.
func (s *Store) RetireUnacceptedAIApply(ctx context.Context, apply model.AIApplyRequest) (proof model.AIUnacceptedApply, err error) {
	if !canonicalUUID(apply.RequestID) || !canonicalUUID(apply.ValidationID) {
		return proof, ErrIntegrity
	}
	if s.protection == nil {
		return proof, ErrHistoryProtectionRequired
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		if apply.Expected.Target.MountID != s.scope.MountID || apply.Expected.IdentityDigest != s.scope.IdentityHash {
			return model.ErrIdentityChanged
		}
		if present, err := aiInventoryTx(tx); err != nil || !present {
			return errors.Join(ErrIntegrity, err)
		}
		if _, err := aiReceiptForApplyTx(tx, apply); !errors.Is(err, ErrNotFound) {
			if err != nil {
				return err
			}
			return model.ErrUnknownResult
		}
		var validation model.AIValidation
		if err := get(tx, "ai_validations", apply.ValidationID, &validation); err != nil {
			return err
		}
		if validation.ID != apply.ValidationID || !validation.Valid || validation.Expected != apply.Expected || validation.CandidateHash != apply.CandidateHash {
			return model.ErrVersionChanged
		}
		meta := tx.Bucket([]byte("meta"))
		source := string(meta.Get([]byte("history_source")))
		if !canonicalUUID(source) {
			return ErrIntegrity
		}
		if err := meta.Put([]byte("ai_canceled:"+apply.RequestID), []byte("1")); err != nil {
			return err
		}
		proof = model.AIUnacceptedApply{Apply: apply, StoreSource: source}
		return nil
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

// AIOriginalInput returns the actual primary source, including explicit drafts.
func (s *Store) AIOriginalInput(ctx context.Context, id string) (out model.BlobID, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var r recoveryRecord
		if er := get(tx, "recovery", "ai:"+id, &r); er != nil {
			return er
		}
		if len(r.Entries) != 1 {
			return ErrIntegrity
		}
		var receipt model.AIApplyReceipt
		if er := get(tx, "ai_receipts", id, &receipt); er != nil {
			return er
		}
		var validation model.AIValidation
		if er := get(tx, "ai_validations", receipt.ValidationID, &validation); er != nil {
			return er
		}
		out = aiOriginalInput(r.Entries[0], validation)
		return nil
	})
	return
}
func aiOriginalInput(original model.Entry, validation model.AIValidation) model.BlobID {
	if validation.Expected.DraftEdited && validation.Expected.DraftHash != "" {
		return model.BlobID(validation.Expected.DraftHash)
	}
	return original.Local
}

// AIFormatOutput is a validated format-only sub-result reconciled into the
// admitted complete target, independently confirmed by its original job F3.
func (s *Store) AIFormatOutput(ctx context.Context, id string) (out model.BlobID, err error) {
	receipt, err := s.AIReceipt(ctx, id)
	if err != nil {
		return out, err
	}
	v, err := s.AIValidation(ctx, receipt.ValidationID)
	if err != nil {
		return out, err
	}
	if v.Converted != "" {
		return v.Converted, nil
	}
	return v.Desired, nil
}
