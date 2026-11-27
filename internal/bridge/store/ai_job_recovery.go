package store

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func aiJobAdmissionDescriptor(id string) bool {
	return id == "retry_not_dispatched" || id == "replan_latest" || id == "resume_dependency"
}

func aiJobRecoveryDescriptor(id string) bool {
	return aiJobAdmissionDescriptor(id) || id == "observe_pending_operation"
}

func aiJobRecoveryBindingTx(tx *bolt.Tx, req model.AIRecoveryRequest) (string, error) {
	r := req.Expected
	if !aiJobRecoveryDescriptor(req.Action.DescriptorID) || req.Action.DescriptorVersion != 1 || req.ActionHash != req.Digest() || len(r.InputHash) != 64 || req.Action.Arguments.EntryID != r.Target.EntryID || req.Action.Arguments.Remote != "" || req.Action.Arguments.OperationID != "" || req.Action.Arguments.DiagnosticCycle != "" && req.Action.Arguments.DiagnosticCycle != r.Target.DiagnosticCycle {
		return "", model.ErrUnsupportedContent
	}
	if _, err := hex.DecodeString(r.InputHash); err != nil {
		return "", ErrIntegrity
	}
	en, j, err := aiRecoveryJobIdentityTx(tx, r)
	if err != nil {
		return "", err
	}
	if en.Local != j.Job.Local {
		return "", model.ErrVersionChanged
	}
	var scope Scope
	if err = get(tx, "meta", "scope", &scope); err != nil {
		return "", err
	}
	return hashAIFailure([]any{scope, en.ID, en.Token, en.Kind, en.Remote, en.Generation, en.Local, j.Job.ID, j.Job.BaseLocal, j.Job.BaseRemote, j.Job.Local, j.Job.Bundle}), nil
}

// AIJobRecoveryPending permits re-entry to the original job admission only.
// It proves neither a successful cloud mutation nor a completed action. The
// engine must still recapture and run all original journal/policy guards.
// Old records without this binding require the versioned adoption protocol.
func (s *Store) AIJobRecoveryPending(ctx context.Context, id string, now time.Time) (pending bool, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var record aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &record); err != nil {
			return err
		}
		if record.Request.ActionID != id || record.Result.ActionID != id {
			return ErrIntegrity
		}
		if !aiJobAdmissionDescriptor(record.Request.Action.DescriptorID) {
			return nil
		}
		if record.Completed != nil || record.StartedAt.IsZero() || record.JobBinding == "" || now.Before(record.Result.RetryAt) || record.Result.Outcome != "pending" && record.Result.Outcome != "unknown" || tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+id)) != nil {
			return nil
		}
		binding, err := aiJobRecoveryBindingTx(tx, record.Request)
		if err != nil {
			return err
		}
		if binding != record.JobBinding {
			return model.ErrVersionChanged
		}
		j, err := jobTx(tx, record.Request.Expected.Target.JobID)
		if err != nil {
			return err
		}
		if j.Online != nil && now.Before(j.Online.NotBefore) {
			return nil
		}
		for i := range j.Operations {
			if _, ok := j.Results[i]; !ok {
				return nil
			}
		}
		pending = j.Job.State == model.StatusBlocked || j.Job.State == model.StatusPaused
		return nil
	})
	return
}

// AdmitAIRecoveryJob commits current original-job identity, cancellation,
// cooldown, policy reauthorization and resume under one writer transaction.
// Only the original executor's fresh verification can permit continuation of
// an awaiting-verification job.
func (s *Store) AdmitAIRecoveryJob(ctx context.Context, req model.AIRecoveryRequest, allowAwaiting bool, now time.Time) error {
	if !aiJobAdmissionDescriptor(req.Action.DescriptorID) {
		return model.ErrUnsupportedContent
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		var record aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", req.ActionID, &record); err != nil {
			return err
		}
		if record.Request != req || record.Result.ActionID != req.ActionID || record.Completed != nil || record.StartedAt.IsZero() || record.JobBinding == "" || record.Result.Outcome != "pending" && record.Result.Outcome != "unknown" || now.Before(record.Result.RetryAt) || tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+req.ActionID)) != nil {
			return model.ErrVersionChanged
		}
		binding, err := aiJobRecoveryBindingTx(tx, req)
		if err != nil {
			return err
		}
		if binding != record.JobBinding {
			return model.ErrVersionChanged
		}
		j, err := jobTx(tx, req.Expected.Target.JobID)
		if err != nil {
			return err
		}
		if j.Online != nil && now.Before(j.Online.NotBefore) {
			return model.ErrUnknownResult
		}
		for i := range j.Operations {
			if _, ok := j.Results[i]; !ok {
				return model.ErrUnknownResult
			}
		}
		if req.RecipeID != "" {
			var rule model.AIRuleRecord
			if err = get(tx, "ai_rules", req.RecipeID, &rule); err != nil {
				return err
			}
			if rule.Quarantined {
				return model.ErrVersionChanged
			}
		}
		if err = reauthorizeAIJobTx(tx, req.Expected, req.ActionID); err != nil {
			return err
		}
		switch j.Job.State {
		case model.StatusPaused, model.StatusBlocked:
			return resumeJobTx(tx, j.Job.ID)
		case model.StatusQueued, model.StatusMerging, model.StatusUploading:
			return nil
		case model.StatusAwaitingVerification:
			if allowAwaiting {
				return nil
			}
		}
		return model.ErrUnknownResult
	})
}
