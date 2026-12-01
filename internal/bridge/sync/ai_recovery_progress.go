package syncer

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

// A successful observation is not automatically a repaired original job.
func (e *Engine) AIRecoveryProgress(ctx context.Context, expected model.AIExpected) (out model.AIRecoveryProgress, err error) {
	// Namespace completion belongs to its exact original journal proof, not the
	// file/jobless shortcut or an ordinary job retry descriptor.
	if err = e.check(ctx); err != nil {
		return out, err
	}
	if expected.Target.NamespaceID != "" || expected.Target.Type == "namespace_op" {
		out.Done, err = e.store.AINamespaceRecoveryDone(ctx, expected)
		if err != nil || out.Done {
			return out, err
		}
		capture, _, er := e.captureAI(ctx, expected.Target)
		if er != nil {
			return out, er
		}
		out.Capture = &capture
		if until := ai.RetryAfterDeadline(capture.Failure); e.now().Before(until) {
			out.RetryAt = until
			return out, nil
		}
		if capture.NamespaceObservation {
			out.PlanKind, out.NextAction = "recover", "observe_pending_operation"
		}
		return out, nil
	}
	target := expected.Target
	scope, err := e.store.Scope(ctx)
	if err != nil {
		return out, err
	}
	if scope.MountID != target.MountID || target.ProfileID != "" && target.ProfileID != scope.ProfileID {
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
		if journal.Job.EntryID != target.EntryID || journal.Job.Generation != expected.Generation {
			return out, model.ErrVersionChanged
		}
		entry, er := e.store.Entry(ctx, target.EntryID)
		if er != nil {
			return out, er
		}
		if entry.Generation != expected.Generation {
			out.Stale = true
			return out, nil
		}
		if er = e.store.ValidateAIRecoveryJobIdentity(ctx, expected); er != nil {
			return out, er
		}
		if journal.Job.State == model.StatusSynced {
			_, err = e.store.VerifiedAIJobSnapshot(ctx, expected)
			out.Done = err == nil
			return out, err
		}
		if journal.Online != nil && e.now().Before(journal.Online.NotBefore) {
			out.RetryAt = journal.Online.NotBefore
			return out, nil
		}
	}
	capture, _, err := e.captureAI(ctx, target)
	if err != nil {
		return out, err
	}
	out.Capture = &capture
	if until := ai.RetryAfterDeadline(capture.Failure); e.now().Before(until) {
		out.RetryAt = until
		return out, nil
	}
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
		bundle := journal.Job.Bundle
		if bundle.ID == "" {
			bundle, er = e.installStartupAIBundle(ctx)
			if er != nil {
				return out, er
			}
		}
		if capture.RemoteFresh && bundle != capture.Expected.Bundle {
			out.PlanKind = "convert"
			return out, nil
		}
		if capture.RemoteFresh {
			entry, er := e.store.Entry(ctx, target.EntryID)
			if er != nil {
				return out, er
			}
			verified, er := e.aiVerifiedPartial(ctx, entry, journal)
			if er != nil {
				return out, er
			}
			if verified {
				out.PlanKind, out.NextAction = "recover", "resume_dependency"
				return out, nil
			}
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
