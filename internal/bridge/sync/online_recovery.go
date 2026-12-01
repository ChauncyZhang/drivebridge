package syncer

import (
	"context"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/online"
	"github.com/rclone/rclone/internal/bridge/store"
)

var errCreationRenameStillTemporary = errors.New("original created object still has its temporary name")

func (e *Engine) retainJobFailure(ctx context.Context, id model.JobID, cause error, previousID string) {
	j, err := e.store.Journal(context.WithoutCancel(ctx), id)
	if err != nil {
		return
	}
	if j.Online != nil && j.Online.Last != nil && j.Online.Last.ID != previousID {
		return
	}
	outcome := "unknown"
	if j.Job.State == model.StatusAwaitingVerification {
		outcome = "dispatched_unconfirmed"
	}
	f := online.Capture(ctx, cause, "update", "unknown", outcome, e.now())
	if j.ErrorCode == "ai_policy_changed" && errors.Is(cause, model.ErrVersionChanged) {
		f.Cause, f.Action = "ai_policy_changed", "wait_policy"
	}
	if errors.Is(cause, store.ErrSpace) {
		f.Cause = "insufficient_space"
		f.Action = "repair_local"
	}
	if errors.Is(cause, history.ErrGitUnavailable) {
		f.Cause = "history_git_unavailable"
		f.Action = "repair_local"
	}
	if errors.Is(cause, errParentPending) {
		f.Cause = "parent_pending"
		f.Action = "wait_dependency"
	}
	_ = e.store.RecordJobOnlineFailure(context.WithoutCancel(ctx), id, f)
}

func (e *Engine) recordEntryOnline(ctx context.Context, id model.EntryID, cause error, phase string) {
	jobs, err := e.store.Pending(context.WithoutCancel(ctx))
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.EntryID == id {
			outcome := "not_dispatched"
			if j.State == model.StatusAwaitingVerification {
				outcome = "dispatched_unconfirmed"
			}
			_ = e.store.RecordJobOnlineFailure(context.WithoutCancel(ctx), j.ID, online.Capture(ctx, cause, "sync", phase, outcome, e.now()))
			return
		}
	}
}

// observePendingCreation has a read-only cloud capability. It returns after
// observation even when a normal pass will later have an original rename left.
func (e *Engine) observePendingCreation(ctx context.Context, j model.Job, op model.CreateOp, observationID ...string) error {
	var body []byte
	var err error
	var prepared store.AICreationObservation
	if len(observationID) > 1 {
		return store.ErrIntegrity
	}
	if len(observationID) == 1 {
		prepared, err = e.store.PrepareAICreationObservation(ctx, observationID[0], op)
		if err != nil {
			return err
		}
	}
	if op.Kind == model.KindDocx {
		body, err = e.read(ctx, op.Input)
		if err != nil {
			return e.failedCreateCheck(ctx, op, "local_state_corrupt", online.AtPhase(err, "create", "local_commit"))
		}
	}
	codec, err := e.codecForBundle(ctx, j.Bundle)
	if err != nil {
		return err
	}
	observed, err := ObserveCreation(ctx, e.source, op, body, codec)
	if err == nil {
		err = online.AtPhase(e.check(ctx), "create", "identity_check")
	}
	if err != nil {
		if observed.Token != "" && op.CandidateToken == "" && op.Token == "" {
			if saveErr := e.store.MarkCreateUncertain(context.WithoutCancel(ctx), op.ID, observed.Token, "", op.FailureCode, e.now()); saveErr != nil {
				return errors.Join(err, saveErr)
			}
		}
		reason := observed.Reason
		if reason == "" {
			reason = creationCheckReason(err)
		}
		return e.failedCreateCheck(ctx, op, reason, err)
	}
	if !observed.Verified {
		return model.ErrUnknownResult
	}
	if op.State == "renaming" && observed.Name != op.FinalName {
		cause := errors.Join(model.ErrUnknownResult, errCreationRenameStillTemporary)
		return e.failedCreateCheck(ctx, op, "rename_unconfirmed", online.AtPhase(cause, "create", "namespace_verify"))
	}
	// Candidate evidence is not ownership. The original executor re-verifies it
	// under its normal admission before BindCreated/remaining mutations.
	if len(observationID) == 1 {
		return e.store.FinishAICreationObservation(ctx, prepared, observed.Token, observed.Revision, observed.ContentHash, observed.NamespaceHash)
	}
	return e.store.ConfirmCreationReadback(ctx, op, observed.Token, observed.Revision, observed.Name)
}

func (e *Engine) creationObservationDue(ctx context.Context, j model.Job) (bool, error) {
	op, err := e.store.CreateForJob(ctx, j.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if op.Kind == model.KindDocx && (op.State == "bound" || op.State == "renaming") {
		journal, err := e.store.Journal(ctx, j.ID)
		if err != nil {
			return false, err
		}
		if journal.CreateListRepair != nil {
			if journal.CreateListRepair.FinalSnapshot == "" {
				return true, e.advanceCreateListRepair(ctx, op, journal)
			}
			if op.State == "bound" && !e.createListRepairPolicy(ctx, journal.CreateListRepair.Policy) {
				proceed, err := e.reauthorizeCreateListRepairRename(ctx, *journal.CreateListRepair)
				if !proceed || err != nil {
					return true, err
				}
			}
			if op.State == "renaming" && j.State == model.StatusBlocked {
				return true, e.reconcileCreateListRepairRename(ctx, j)
			}
			// The original executor can verify an already-dispatched rename
			// independent of AI policy. It will not replay an unknown rename.
			return false, nil
		}
		if op.State == "bound" && op.NeedsAttention && op.CheckReason == "content_mismatch" {
			return e.startCreateListRepair(ctx, op)
		}
	}
	if op.NeedsAttention || op.State == "finished" || op.State == "recreated" || op.State == "not_dispatched" {
		return false, nil
	}
	if op.ObservationOnly || j.State == model.StatusAwaitingVerification && !op.ObservationReady {
		if e.now().Before(op.NextCheckAt) {
			return true, nil
		}
		return true, e.observePendingCreation(ctx, j, op)
	}
	return false, nil
}

func createObservationFailure(ctx context.Context, cause error, reason string, now time.Time) model.OnlineFailure {
	f := online.Capture(ctx, cause, "create", "readback", "dispatched_unconfirmed", now)
	if errors.Is(cause, errCreationRenameStillTemporary) {
		f.Cause, f.Action = "rename_unconfirmed", "observe_only"
	}
	switch reason {
	case "local_state_corrupt":
		if f.Cause == "unclassified_error" {
			f.Cause = "local_state_corrupt"
		}
		f.Action = "repair_local"
	case "not_found":
		f.Cause = "resource_missing_unconfirmed"
		f.Action = "observe_only"
	case "multiple_matches":
		f.Cause = "multiple_candidates"
		f.Action = "review_conflict"
	case "content_mismatch":
		f.Cause = "content_mismatch"
		f.Action = "review_conflict"
	case "location_changed":
		f.Cause = "resource_location_changed"
		f.Action = "review_conflict"
	}
	return f
}
