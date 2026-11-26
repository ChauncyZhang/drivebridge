package syncer

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/model"
)

// A successful observation is not automatically a repaired original job.
func (e *Engine) AIRecoveryProgress(ctx context.Context, expected model.AIExpected) (out model.AIRecoveryProgress, err error) {
	target := expected.Target
	scope, err := e.store.Scope(ctx)
	if err != nil {
		return out, err
	}
	if scope.MountID != target.MountID {
		return out, model.ErrIdentityChanged
	}
	if target.JobID == "" {
		out.Done = target.ConflictID == ""
		if out.Done {
			return out, nil
		}
	}
	if target.JobID != "" {
		journal, er := e.store.Journal(ctx, target.JobID)
		if er != nil {
			return out, er
		}
		if journal.Job.State == model.StatusSynced && journal.ConfirmedSnapshot != "" {
			out.Done = true
			return out, nil
		}
		entry, er := e.store.Entry(ctx, target.EntryID)
		if er != nil {
			return out, er
		}
		if entry.Generation != journal.Job.Generation {
			out.Stale = true
			return out, nil
		}
	}
	capture, _, err := e.captureAI(ctx, target)
	if err != nil {
		return out, err
	}
	out.Capture = &capture
	if capture.RemoteFresh && (capture.Status == model.StatusConflict || capture.Failure.Cause == "unsupported_content" || capture.Failure.Cause == "ai_rule_quarantined") {
		out.PlanKind = "merge"
		if capture.Failure.Cause == "unsupported_content" || capture.Failure.Cause == "ai_rule_quarantined" {
			out.PlanKind = "convert"
		}
		return out, nil
	}
	if target.JobID != "" {
		journal, er := e.store.Journal(ctx, target.JobID)
		if er != nil {
			return out, er
		}
		if capture.RemoteFresh && journal.Job.Bundle != capture.Expected.Bundle {
			out.PlanKind = "convert"
			return out, nil
		}
		if op, er := e.store.CreateForJob(ctx, target.JobID); er == nil && op.ObservationReady && !op.NeedsAttention {
			out.PlanKind = "recover"
			out.NextAction = "resume_dependency"
			return out, nil
		}
	}
	out.PlanKind = "recover"
	if capture.Failure.Outcome == "dispatched_unconfirmed" {
		out.NextAction = "observe_pending_operation"
	} else if (capture.RemoteFresh || capture.RecoveryDomain == "binary") && target.JobID != "" {
		out.NextAction = "retry_not_dispatched"
	}
	return out, nil
}
