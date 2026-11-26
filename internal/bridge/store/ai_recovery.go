package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type aiRecoveryRecord struct {
	Request   model.AIRecoveryRequest
	Result    model.AIActionResult
	Completed *model.AICompletedRecovery
}

// BeginAIRecovery is an immutable intent, committed before any action executes.
func (s *Store) BeginAIRecovery(ctx context.Context, req model.AIRecoveryRequest) (result model.AIActionResult, started bool, err error) {
	if uuid.Validate(req.ActionID) != nil || len(req.ActionHash) != 64 {
		return result, false, ErrIntegrity
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		if tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+req.ActionID)) != nil {
			return model.ErrVersionChanged
		}
		if req.RecipeID != "" {
			var rule model.AIRuleRecord
			if er := get(tx, "ai_rules", req.RecipeID, &rule); er != nil {
				return er
			}
			if rule.Quarantined {
				return model.ErrVersionChanged
			}
		}
		b := tx.Bucket([]byte("ai_recovery_receipts"))
		var old aiRecoveryRecord
		if raw := b.Get([]byte(req.ActionID)); raw != nil {
			if json.Unmarshal(raw, &old) != nil {
				return ErrIntegrity
			}
			if old.Request.ActionHash != req.ActionHash {
				return model.ErrVersionChanged
			}
			result = old.Result
			return nil
		}
		args := req.Action.Arguments
		args.DiagnosticCycle = req.Expected.Target.DiagnosticCycle
		raw, _ := json.Marshal([]any{req.Expected.InputHash, req.Expected.Target, req.Action.DescriptorID, req.Action.DescriptorVersion, args})
		sum := sha256.Sum256(raw)
		key := []byte("ai_action_input:" + hex.EncodeToString(sum[:]))
		if previous := tx.Bucket([]byte("meta")).Get(key); previous != nil && string(previous) != req.ActionID {
			return model.ErrAIRepeatedAction
		}
		if err := tx.Bucket([]byte("meta")).Put(key, []byte(req.ActionID)); err != nil {
			return err
		}
		result = model.AIActionResult{ActionID: req.ActionID, Outcome: "pending"}
		started = true
		return put(tx, "ai_recovery_receipts", req.ActionID, aiRecoveryRecord{Request: req, Result: result})
	})
	return
}
func (s *Store) FinishAIRecovery(ctx context.Context, id string, result model.AIActionResult, completed *model.AICompletedRecovery) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		var old aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &old); err != nil {
			return err
		}
		if old.Completed != nil {
			return nil
		}
		if result.ActionID != id || completed != nil && (completed.ActionID != id || result.Outcome != "completed") {
			return ErrIntegrity
		}
		old.Result = result
		old.Completed = completed
		return put(tx, "ai_recovery_receipts", id, old)
	})
}
func (s *Store) AIRecoveryReceipt(ctx context.Context, id string) (out model.AICompletedRecovery, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var old aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &old); err != nil {
			return err
		}
		if old.Completed == nil {
			return model.ErrUnknownResult
		}
		out = *old.Completed
		return nil
	})
	return
}

func (s *Store) AIRecoveryIntent(ctx context.Context, id string) (out model.AIRecoveryRequest, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var r aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &r); err != nil {
			return err
		}
		out = r.Request
		return nil
	})
	return
}
