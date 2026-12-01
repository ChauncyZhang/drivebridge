package store

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// RecordAIEvaluationFileUpload records the transport result against the
// existing prepared AI upload. It cannot create a repair or admit a write.
func (s *Store) RecordAIEvaluationFileUpload(ctx context.Context, id model.JobID, response bool) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, err := jobTx(tx, id)
		if err != nil {
			return err
		}
		if r.ResolutionOrigin != "ai" {
			return nil
		}
		entry, err := liveJobEntry(tx, r)
		if err != nil {
			return err
		}
		if !model.IsAIEvaluationFile(entry) || entry.Generation != r.Job.Generation ||
			r.Job.State != model.StatusUploading || r.Job.Plan == "" || r.EvaluationRepair != nil ||
			len(r.Operations) != 0 || r.Desired != r.Job.Local {
			return model.ErrVersionChanged
		}
		r.EvaluationRepair, err = evaluationRepairEvidenceTx(tx, r, r.Desired, 1, response, time.Now().UTC(), nil)
		if err != nil {
			return err
		}
		return saveJob(tx, r)
	})
}

func evaluationRepairEvidenceTx(tx *bolt.Tx, r jobRecord, candidate model.BlobID, dispatches int, response bool,
	recordedAt time.Time, document *model.AIEvaluationDocumentOperations) (*model.AIEvaluationRepairEvidence, error) {
	var requestID string
	if err := get(tx, "meta", "ai_job_request:"+string(r.Job.ID), &requestID); err != nil {
		return nil, err
	}
	var receipt model.AIApplyReceipt
	if err := get(tx, "ai_receipts", requestID, &receipt); err != nil {
		return nil, err
	}
	var validation model.AIValidation
	if err := get(tx, "ai_validations", receipt.ValidationID, &validation); err != nil {
		return nil, err
	}
	if receipt.RequestID != requestID || receipt.EntryID != r.Job.EntryID || receipt.Generation != r.Job.Generation ||
		receipt.CandidateHash != string(candidate) || r.Job.Local != candidate ||
		validation.ID != receipt.ValidationID || !validation.Valid || validation.Desired != candidate ||
		validation.CandidateHash != receipt.CandidateHash || validation.Expected.Target.EntryID != r.Job.EntryID ||
		validation.Expected.PolicyRevision != r.PolicyRevision || validation.Expected.Bundle != r.Job.Bundle ||
		r.DecisionHash == "" || validation.DecisionHash != r.DecisionHash {
		return nil, ErrIntegrity
	}
	result := model.AIEvaluationRepairEvidence{RequestID: requestID, JobID: r.Job.ID, CandidateSHA256: string(candidate),
		Dispatches: dispatches, ProviderResponse: response, RecordedAt: recordedAt, PolicyRevision: r.PolicyRevision,
		Bundle: r.Job.Bundle, DecisionSHA256: r.DecisionHash, Plan: validation.EvaluationPlan, DocumentOperations: document}
	if !result.Matches(receipt) || result.Plan != nil && !result.Plan.MatchesInput(validation.InputHash) {
		return nil, ErrIntegrity
	}
	return &result, nil
}

// EvaluationFileRepairEvidence reads dispatch evidence only for the original
// completed receipt, after independently observing the result.
func (s *Store) EvaluationFileRepairEvidence(ctx context.Context, completed model.AICompletedRepair) (out *model.AIEvaluationRepairEvidence, err error) {
	receipt := completed.Receipt
	err = s.view(ctx, func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		r, err := jobTx(tx, receipt.JobID)
		if err != nil {
			return err
		}
		e, err := entryTx(tx, receipt.EntryID)
		if err != nil {
			return err
		}
		document := model.IsAIEvaluationDocument(e)
		if !document && !model.IsAIEvaluationFile(e) || e.Generation != receipt.Generation || e.RemoteCheckpoint != completed.FinalSnapshot ||
			r.Superseded || r.Job.State != model.StatusSynced || r.ConfirmedSnapshot != completed.FinalSnapshot {
			return model.ErrVersionChanged
		}
		proof := r.EvaluationRepair
		if !document && proof == nil {
			return nil
		}
		var current model.AIApplyReceipt
		if err := get(tx, "ai_receipts", receipt.RequestID, &current); err != nil {
			return err
		}
		if current != receipt {
			return ErrIntegrity
		}
		if document {
			out, err = evaluationDocumentRepairEvidenceTx(tx, e, r, completed)
			return err
		}
		if !proof.Matches(receipt) || proof.PolicyRevision != r.PolicyRevision ||
			proof.Bundle != r.Job.Bundle || proof.DecisionSHA256 != r.DecisionHash || proof.RecordedAt.After(r.CompletedAt) ||
			(proof.Dispatches == 0) != (r.Job.Plan == "") || proof.Plan != nil && !proof.Plan.MatchesInput(completed.InputHash) {
			return ErrIntegrity
		}
		out = proof
		return nil
	})
	return out, err
}
