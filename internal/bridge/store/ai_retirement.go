package store

import (
	"context"
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) CompletedAIRepair(ctx context.Context, id string) (out model.AICompletedRepair, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var receipt model.AIApplyReceipt
		if err := get(tx, "ai_receipts", id, &receipt); err != nil {
			if err == ErrNotFound {
				return model.ErrAIReceiptAbsent
			}
			return err
		}
		row, err := completedAIRepairTx(tx, receipt)
		out = row.Proof
		return err
	})
	return
}

func completedAIRepairTx(tx *bolt.Tx, receipt model.AIApplyReceipt) (model.AIRetiredRepair, error) {
	var out model.AIRetiredRepair
	journal, err := jobTx(tx, receipt.JobID)
	if err != nil {
		return out, err
	}
	if journal.Superseded {
		return out, model.ErrVersionChanged
	}
	switch journal.Job.State {
	case model.StatusBlocked, model.StatusPaused, model.StatusConflict:
		return out, model.ErrAIJobBlocked
	case model.StatusSynced:
		if journal.ConfirmedSnapshot == "" {
			return out, model.ErrUnknownResult
		}
	default:
		return out, model.ErrUnknownResult
	}
	var validation model.AIValidation
	if err := get(tx, "ai_validations", receipt.ValidationID, &validation); err != nil {
		return out, err
	}
	out.Request = model.AIApplyRequest{RequestID: receipt.RequestID, ValidationID: receipt.ValidationID,
		CandidateHash: receipt.CandidateHash, Expected: validation.Expected}
	out.Proof = model.AICompletedRepair{Receipt: receipt, FinalSnapshot: journal.ConfirmedSnapshot,
		InputHash: validation.InputHash, OutputHash: receipt.CandidateHash, ValidationHash: hashAIFailure(validation)}
	return out, nil
}

// AIRetirementEvidence projects only independently completed AI operations.
// Unresolved accepted requests still need the original Store and its references.
func (s *Store) AIRetirementEvidence(ctx context.Context) (out model.AIRetirementEvidence, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		present, err := aiInventoryTx(tx)
		if err != nil {
			return err
		}
		if !present {
			return ErrIntegrity
		}
		if err := tx.Bucket([]byte("ai_receipts")).ForEach(func(key, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var receipt model.AIApplyReceipt
			if json.Unmarshal(raw, &receipt) != nil || receipt.RequestID != string(key) {
				return ErrIntegrity
			}
			row, err := completedAIRepairTx(tx, receipt)
			if err != nil {
				return err
			}
			out.Repairs = append(out.Repairs, row)
			return nil
		}); err != nil {
			return err
		}
		return tx.Bucket([]byte("ai_recovery_receipts")).ForEach(func(key, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var record aiRecoveryRecord
			if json.Unmarshal(raw, &record) != nil || record.Request.ActionID != string(key) || record.Result.ActionID != string(key) {
				return ErrIntegrity
			}
			if record.Completed == nil {
				return model.ErrUnknownResult
			}
			if record.Result.Outcome != "completed" || record.Request.Expected.Target.NamespaceID != "" && record.NamespaceBinding == "" {
				return ErrIntegrity
			}
			out.Recoveries = append(out.Recoveries, model.AIRetiredRecovery{Request: record.Request, Proof: *record.Completed})
			return nil
		})
	})
	return
}
