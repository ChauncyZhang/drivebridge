package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"time"
)

func (e *Engine) AIRecoveryDescriptors() []ai.ActionDescriptor {
	return ai.RecoveryDescriptors(e.deps.RefreshDirectories != nil)
}
func (e *Engine) AIRecoveryReceipt(ctx context.Context, id string) (model.AICompletedRecovery, error) {
	return e.store.AIRecoveryReceipt(ctx, id)
}

func (e *Engine) ExecuteAIRecovery(ctx context.Context, req model.AIRecoveryRequest) (result model.AIActionResult, err error) {
	if req.ActionHash != ai.RecoveryHash(req) || req.Action.Arguments.EntryID != req.Expected.Target.EntryID || req.Action.Arguments.Remote != "" || req.Action.Arguments.OperationID != "" || req.Action.DescriptorVersion != 1 {
		return result, model.ErrUnsupportedContent
	}
	found := false
	for _, d := range e.AIRecoveryDescriptors() {
		found = found || d.ID == req.Action.DescriptorID
	}
	if !found {
		return result, model.ErrUnsupportedContent
	}
	// A completed receipt is authoritative even after the capture changes.
	if receipt, er := e.store.AIRecoveryReceipt(ctx, req.ActionID); er == nil {
		if receipt.Expected != req.Expected || receipt.DescriptorID != req.Action.DescriptorID {
			return result, model.ErrVersionChanged
		}
		result, _, err = e.store.BeginAIRecovery(ctx, req)
		return
	}
	capture, _, err := e.captureAI(ctx, req.Expected.Target)
	if err != nil {
		return result, err
	}
	if capture.Expected != req.Expected {
		return result, model.ErrVersionChanged
	}
	settings, err := e.aiSettings(ctx, req.Expected.Target.MountID)
	if err != nil || settings.Mode != "auto" || settings.PolicyRevision != req.Expected.PolicyRevision {
		return result, model.ErrVersionChanged
	}
	if seconds := capture.Failure.RetryAfterSeconds; seconds > 0 {
		until := capture.Failure.At.Add(time.Duration(seconds) * time.Second)
		if e.now().Before(until) {
			return model.AIActionResult{ActionID: req.ActionID, Outcome: "cooldown", RetryAt: until}, nil
		}
	}
	unlock, err := e.entryLock(ctx, req.Expected.Target.EntryID)
	if err != nil {
		return result, err
	}
	defer unlock()
	en, err := e.store.Entry(ctx, req.Expected.Target.EntryID)
	if err != nil {
		return result, err
	}
	if en.Generation != req.Expected.Generation {
		return result, model.ErrVersionChanged
	}
	var started bool
	err = e.withAIAdmission(ctx, func() error {
		current, er := e.aiSettings(ctx, req.Expected.Target.MountID)
		if er != nil {
			return er
		}
		if current.Mode != "auto" || current.PolicyRevision != req.Expected.PolicyRevision {
			return model.ErrVersionChanged
		}
		result, started, er = e.store.BeginAIRecovery(ctx, req)
		return er
	})
	if err != nil || !started {
		return result, err
	}
	completed := model.AICompletedRecovery{ActionID: req.ActionID, DescriptorID: req.Action.DescriptorID, DescriptorVersion: 1, Expected: req.Expected, BeforeEvidenceHash: req.Expected.InputHash}
	var effect any
	verified := true
	switch req.Action.DescriptorID {
	case "refresh_document":
		if !capture.RemoteFresh || capture.RemoteSnapshot == "" {
			err = model.ErrUnknownResult
			break
		}
		sn, er := e.store.Snapshot(ctx, capture.RemoteSnapshot)
		err = er
		effect = sn
	case "refresh_directory":
		err = e.deps.RefreshDirectories(ctx)
		if err == nil {
			effect = struct {
				Mount model.MountID
				At    time.Time
			}{req.Expected.Target.MountID, e.now()}
		}
	case "observe_pending_operation":
		effect, err = e.observeAIPending(ctx, en, req.Expected.Target.JobID)
	case "retry_not_dispatched", "replan_latest", "resume_dependency":
		verified = false
		// Admission schedules only the existing durable job. Never replace an
		// unknown operation by generating another job or clearing its plan.
		var j store.JobJournal
		j, err = e.store.Journal(ctx, req.Expected.Target.JobID)
		if err != nil {
			break
		}
		for i := range j.Operations {
			if _, ok := j.Results[i]; !ok {
				err = model.ErrUnknownResult
				break
			}
		}
		if err != nil {
			break
		}
		if j.Job.State == model.StatusAwaitingVerification {
			err = model.ErrUnknownResult
			break
		}
		err = e.withAIAdmission(ctx, func() error {
			s, er := e.aiSettings(ctx, req.Expected.Target.MountID)
			if er != nil {
				return er
			}
			if s.Mode != "auto" || s.PolicyRevision != req.Expected.PolicyRevision {
				return model.ErrVersionChanged
			}
			return e.store.ResumeJob(ctx, j.Job.ID)
		})
		if err == nil {
			effect = struct {
				Job   model.JobID
				State string
			}{j.Job.ID, "admitted"}
			e.retryMu.Lock()
			delete(e.retries, j.Job.ID)
			e.retryMu.Unlock()
			e.dispatchMu.RLock()
			dispatcher := e.dispatcher
			e.dispatchMu.RUnlock()
			if dispatcher != nil {
				dispatcher.admit(en.ID, en.Generation)
			}
		}
	default:
		err = model.ErrUnsupportedContent
	}
	result.ActionID = req.ActionID
	var proof *model.AICompletedRecovery
	if err == nil && verified {
		completed.AfterEvidenceHash = hashAIValue(effect)
		completed.VerificationHash = hashAIValue([]any{req.ActionHash, completed.BeforeEvidenceHash, completed.AfterEvidenceHash})
		completed.Outcome = "completed"
		completed.CompletedAt = e.now()
		proof = &completed
		result.Outcome = "completed"
		result.EvidenceRefs = []string{completed.VerificationHash}
	} else if err == nil {
		result.Outcome = "pending"
	} else {
		result.Outcome = "unknown"
	}
	saveErr := e.store.FinishAIRecovery(context.WithoutCancel(ctx), req.ActionID, result, proof)
	if saveErr != nil {
		return result, saveErr
	}
	if err != nil && !errors.Is(err, model.ErrUnknownResult) {
		return result, err
	}
	return result, nil
}

// Observe only: this deliberately does not call SyncEntry, which can plan the
// next mutation after a successful readback.
func (e *Engine) observeAIPending(ctx context.Context, en model.Entry, id model.JobID) (any, error) {
	journal, err := e.store.Journal(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx = withAIBundle(ctx, journal.Job.Bundle)
	if op, er := e.store.CreateForJob(ctx, id); er == nil {
		if er = e.observePendingCreation(ctx, journal.Job, op); er != nil {
			return nil, er
		}
		return e.store.CreateForJob(ctx, id)
	}
	if en.Kind != model.KindDocx {
		return nil, model.ErrUnknownResult
	}
	codec, err := e.codecForBundle(ctx, journal.Job.Bundle)
	if err != nil {
		return nil, err
	}
	observed := 0
	for i, op := range journal.Operations {
		if _, ok := journal.Results[i]; ok {
			continue
		}
		var payload stepPayload
		if json.Unmarshal(op.Payload, &payload) != nil {
			return nil, model.ErrUnknownResult
		}
		_, before, er := e.loadDoc(ctx, payload.BeforeSnapshot)
		if er != nil {
			return nil, er
		}
		after, view, er := e.fetchDocProjection(ctx, en.Token, before.ProjectionVersion)
		if er != nil {
			return nil, er
		}
		if er = codec.Verify(before, view, op); er != nil {
			return nil, model.ErrUnknownResult
		}
		if er = e.recordReadback(ctx, id, i, after); er != nil {
			return nil, er
		}
		observed++
	}
	if observed == 0 {
		return nil, model.ErrUnknownResult
	}
	return struct {
		Job      model.JobID
		Verified int
	}{id, observed}, nil
}
