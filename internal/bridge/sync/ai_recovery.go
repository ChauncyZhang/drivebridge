package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/online"
	"github.com/rclone/rclone/internal/bridge/store"
	"time"
)

func (e *Engine) AIRecoveryDescriptors() []ai.ActionDescriptor {
	return ai.RecoveryDescriptors(e.deps.AIRefreshDirectory != nil)
}
func (e *Engine) AIRecoveryReceipt(ctx context.Context, id string) (model.AICompletedRecovery, error) {
	proof, err := e.store.AIRecoveryReceipt(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return proof, model.ErrAIReceiptAbsent
	}
	if !errors.Is(err, model.ErrUnknownResult) {
		return proof, err
	}
	intent, err := e.store.AIRecoveryIntent(ctx, id)
	if err != nil {
		return proof, err
	}
	if intent.Expected.Target.NamespaceID != "" {
		proof, err = e.resolveAINamespaceReceipt(ctx, id)
		if !errors.Is(err, model.ErrUnknownResult) {
			return proof, err
		}
		if _, err = e.executeAINamespaceRecovery(ctx, intent); err != nil {
			return proof, err
		}
		return e.store.AIRecoveryReceipt(ctx, id)
	}
	switch intent.Action.DescriptorID {
	case "refresh_document", "refresh_metadata":
		pending, er := e.store.AIReadRecoveryPending(ctx, id, e.now())
		if er != nil {
			return proof, er
		}
		if !pending {
			return proof, model.ErrUnknownResult
		}
		settings, er := e.aiSettings(ctx, intent.Expected.Target.MountID)
		if er != nil || settings.Mode != "auto" || settings.PolicyRevision != intent.Expected.PolicyRevision {
			return proof, model.ErrUnknownResult
		}
		if e.deps.AIRequestAllowed != nil {
			if er = e.deps.AIRequestAllowed(ctx, id); er != nil {
				return proof, er
			}
		}
		if _, er = e.ExecuteAIRecovery(ctx, intent); er != nil {
			return proof, er
		}
		return e.store.AIRecoveryReceipt(ctx, id)
	case "refresh_directory":
		if err = e.check(ctx); err != nil {
			return proof, err
		}
		return e.store.ResolveAIDirectoryRecovery(ctx, id)
	case "retry_not_dispatched", "replan_latest", "resume_dependency", "observe_pending_operation":
	default:
		return proof, model.ErrUnknownResult
	}
	if err = e.check(ctx); err != nil {
		return proof, err
	}
	snapshot, err := e.store.VerifiedAIJobSnapshot(ctx, intent.Expected)
	if err != nil {
		if errors.Is(err, model.ErrUnknownResult) && intent.Action.DescriptorID == "observe_pending_operation" {
			observed, er := e.store.PrepareAIObservedRecovery(ctx, id)
			if er != nil {
				return proof, er
			}
			verified, er := e.aiVerifiedPartial(ctx, observed.Entry, observed.Journal)
			if er != nil {
				return proof, er
			}
			if !verified {
				return proof, model.ErrUnknownResult
			}
			return e.store.FinishAIObservedRecovery(ctx, observed)
		}
		if errors.Is(err, model.ErrUnknownResult) && intent.Action.DescriptorID != "observe_pending_operation" {
			pending, er := e.store.AIJobRecoveryPending(ctx, id, e.now())
			if er != nil {
				return proof, er
			}
			if pending {
				settings, er := e.aiSettings(ctx, intent.Expected.Target.MountID)
				if er != nil || settings.Mode != "auto" || settings.PolicyRevision != intent.Expected.PolicyRevision {
					return proof, model.ErrUnknownResult
				}
				if e.deps.AIRequestAllowed != nil {
					if er = e.deps.AIRequestAllowed(ctx, id); er != nil {
						return proof, er
					}
				}
				if _, er = e.ExecuteAIRecovery(ctx, intent); er != nil {
					return proof, er
				}
			}
		}
		return proof, err
	}
	proof = model.AICompletedRecovery{ActionID: id, DescriptorID: intent.Action.DescriptorID, DescriptorVersion: intent.Action.DescriptorVersion, Expected: intent.Expected, BeforeEvidenceHash: intent.Expected.InputHash, AfterEvidenceHash: hashAIValue(snapshot), Outcome: "completed", CompletedAt: e.now()}
	proof.VerificationHash = hashAIValue([]any{intent.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
	err = e.store.FinishAIRecovery(ctx, id, model.AIActionResult{ActionID: id, Outcome: "completed", EvidenceRefs: []string{proof.VerificationHash}}, &proof)
	return proof, err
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
	if req.Expected.Target.NamespaceID != "" {
		return e.executeAINamespaceRecovery(ctx, req)
	}
	// A completed receipt is authoritative even after the capture changes.
	if receipt, er := e.store.AIRecoveryReceipt(ctx, req.ActionID); er == nil {
		if receipt.Expected != req.Expected || receipt.DescriptorID != req.Action.DescriptorID {
			return result, model.ErrVersionChanged
		}
		result, _, err = e.store.BeginAIRecovery(ctx, req)
		return
	}
	if req.Action.DescriptorID == "refresh_document" || req.Action.DescriptorID == "refresh_metadata" {
		if e.deps.AIRequestAllowed != nil {
			if er := e.deps.AIRequestAllowed(ctx, req.ActionID); er != nil {
				return result, er
			}
		}
		if prior, er := e.store.AIRecoveryIntent(ctx, req.ActionID); er == nil {
			if prior.ActionHash != req.ActionHash {
				return result, model.ErrVersionChanged
			}
			pending, er := e.store.AIReadRecoveryPending(ctx, req.ActionID, e.now())
			if er != nil {
				return result, er
			}
			if !pending {
				return model.AIActionResult{ActionID: req.ActionID, Outcome: "unknown"}, nil
			}
		} else if !errors.Is(er, store.ErrNotFound) {
			return result, er
		}
	}
	capture, _, err := e.captureAI(ctx, req.Expected.Target)
	if err != nil {
		return result, err
	}
	if capture.Expected != req.Expected {
		if req.Action.DescriptorID == "refresh_document" || req.Action.DescriptorID == "refresh_metadata" {
			if until := ai.RetryAfterDeadline(capture.Failure); e.now().Before(until) {
				if er := e.store.DeferAIReadRecovery(context.WithoutCancel(ctx), req, until); er != nil && !errors.Is(er, store.ErrNotFound) {
					return result, er
				}
			}
		}
		return result, model.ErrVersionChanged
	}
	if req.FailureCause != capture.Failure.Cause || req.Action.Arguments.DiagnosticCycle != "" && req.Action.Arguments.DiagnosticCycle != req.Expected.Target.DiagnosticCycle {
		return result, model.ErrVersionChanged
	}
	settings, err := e.aiSettings(ctx, req.Expected.Target.MountID)
	if err != nil || settings.Mode != "auto" || settings.PolicyRevision != req.Expected.PolicyRevision {
		return result, model.ErrVersionChanged
	}
	if until := ai.RetryAfterDeadline(capture.Failure); e.now().Before(until) {
		return model.AIActionResult{ActionID: req.ActionID, Outcome: "cooldown", RetryAt: until}, nil
	}
	var observations []store.AIReadObservation
	if (req.Action.DescriptorID == "refresh_document" || req.Action.DescriptorID == "refresh_metadata") && capture.RemoteFresh && capture.RemoteSnapshot != "" {
		observed, er := e.store.PrepareAIReadObservation(ctx, capture.RemoteSnapshot)
		if er != nil {
			return result, er
		}
		observations = append(observations, observed)
	}
	ctx, unlock, err := e.entryLock(ctx, req.Expected.Target.EntryID)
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
	err = e.withAIAdmission(ctx, func(ctx context.Context) error {
		if e.deps.AIRequestAllowed != nil {
			if er := e.deps.AIRequestAllowed(ctx, req.ActionID); er != nil {
				return er
			}
		}
		if req.RecipeID != "" && e.deps.AIAllowedRules != nil {
			if er := e.deps.AIAllowedRules(ctx, []string{req.RecipeID}); er != nil {
				return er
			}
		}
		current, er := e.aiSettings(ctx, req.Expected.Target.MountID)
		if er != nil {
			return er
		}
		if current.Mode != "auto" || current.PolicyRevision != req.Expected.PolicyRevision {
			return model.ErrVersionChanged
		}
		result, started, er = e.store.BeginAIRecovery(ctx, req, observations...)
		return er
	})
	if err == nil && !started && (req.Action.DescriptorID == "refresh_document" || req.Action.DescriptorID == "refresh_metadata") {
		started, err = e.store.AIReadRecoveryPending(ctx, req.ActionID, e.now())
	}
	if err == nil && !started && (req.Action.DescriptorID == "retry_not_dispatched" || req.Action.DescriptorID == "replan_latest" || req.Action.DescriptorID == "resume_dependency") {
		started, err = e.store.AIJobRecoveryPending(ctx, req.ActionID, e.now())
	}
	if err != nil || !started {
		return result, err
	}
	completed := model.AICompletedRecovery{ActionID: req.ActionID, DescriptorID: req.Action.DescriptorID, DescriptorVersion: 1, Expected: req.Expected, BeforeEvidenceHash: req.Expected.InputHash}
	var effect any
	verified := true
	switch req.Action.DescriptorID {
	case "refresh_document", "refresh_metadata":
		if en.Kind == model.KindFile && !model.IsMarkdownFile(en) {
			snapshot, er := e.observeFileForAIRead(ctx, en.Token, req.ActionID)
			err = er
			effect = snapshot
			break
		}
		if !capture.RemoteFresh || capture.RemoteSnapshot == "" {
			err = model.ErrUnknownResult
			break
		}
		sn, er := e.store.Snapshot(ctx, capture.RemoteSnapshot)
		err = er
		effect = sn
	case "refresh_directory":
		if en.Kind != model.KindFolder || e.deps.AIRefreshDirectory == nil {
			err = model.ErrUnsupportedContent
			break
		}
		before, er := e.store.Metadata(ctx, en.ID)
		if er != nil {
			err = er
			break
		}
		err = e.deps.AIRefreshDirectory(ctx, en.ID)
		if err == nil {
			latest, er := e.store.Entry(ctx, en.ID)
			if er != nil {
				err = er
				break
			}
			after, er := e.store.Metadata(ctx, en.ID)
			if er != nil {
				err = er
				break
			}
			if latest.Token != en.Token || latest.Remote != en.Remote || !after.DirectoryVerifiedAt.After(before.DirectoryVerifiedAt) || after.DirectoryOnline != nil && !after.DirectoryOnline.Resolved {
				err = model.ErrUnknownResult
				break
			}
			effect = struct {
				Entry      model.EntryID
				VerifiedAt time.Time
			}{en.ID, after.DirectoryVerifiedAt}
		}
	case "observe_pending_operation":
		effect, err = e.observeAIPending(ctx, en, req.Expected.Target.JobID, req.ActionID)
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
		knownCreate := false
		if op, er := e.store.CreateForJob(ctx, j.Job.ID); er == nil {
			pending := op.State == "prepared" || op.State == "unknown" || op.State == "bound" || op.State == "renaming"
			knownCreate = pending && op.ObservationReady && !op.NeedsAttention && op.CandidateToken != "" && op.JobID == j.Job.ID && op.EntryID == en.ID && op.Generation == en.Generation && op.Kind == en.Kind && op.Input == j.Job.Local && op.Bundle == j.Job.Bundle
		}
		if en.Kind == model.KindFile && j.Job.Plan != "" && !knownCreate {
			err = model.ErrUnknownResult
			break
		}
		knownPartial, er := e.aiVerifiedPartial(ctx, en, j)
		if er != nil {
			err = er
			break
		}
		if j.Job.State == model.StatusAwaitingVerification && !knownCreate && !knownPartial {
			err = model.ErrUnknownResult
			break
		}
		err = e.withAIAdmission(ctx, func(ctx context.Context) error {
			if e.deps.AIRequestAllowed != nil {
				if er := e.deps.AIRequestAllowed(ctx, req.ActionID); er != nil {
					return er
				}
			}
			s, er := e.aiSettings(ctx, req.Expected.Target.MountID)
			if er != nil {
				return er
			}
			if s.Mode != "auto" || s.PolicyRevision != req.Expected.PolicyRevision {
				return model.ErrVersionChanged
			}
			originalRequest, canceled, er := e.store.AIJobRequest(ctx, j.Job.ID)
			if er != nil {
				return er
			}
			if canceled {
				return model.ErrVersionChanged
			}
			if originalRequest != "" && e.deps.AIRequestAllowed != nil {
				if er = e.deps.AIRequestAllowed(ctx, originalRequest); er != nil {
					return er
				}
			}
			learned, er := e.checkAIBundle(ctx, j.Job.Bundle)
			if er != nil {
				return er
			}
			if learned && !s.UseLearnedRules {
				return model.ErrUnsupportedContent
			}
			return e.store.AdmitAIRecoveryJob(ctx, req, knownCreate || knownPartial, e.now())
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
				_ = dispatcher.manual(ctx, en.ID, en.Generation)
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
		if req.Action.DescriptorID == "refresh_document" || req.Action.DescriptorID == "refresh_metadata" {
			result.RetryAt = ai.RetryAfterDeadline(online.Capture(ctx, err, "update", "readback", "not_dispatched", e.now()))
			if result.RetryAt.IsZero() {
				result.RetryAt = e.now().Add(30 * time.Second)
			}
		}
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
func (e *Engine) observeAIPending(ctx context.Context, en model.Entry, id model.JobID, observationID ...string) (any, error) {
	journal, err := e.store.Journal(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx = withAIBundle(ctx, journal.Job.Bundle)
	if op, er := e.store.CreateForJob(ctx, id); er == nil {
		if er = e.observePendingCreation(ctx, journal.Job, op, observationID...); er != nil {
			return nil, er
		}
		return e.store.CreateForJob(ctx, id)
	}
	if en.Kind == model.KindFile {
		desired := journal.Desired
		if desired == "" {
			desired = journal.Job.Local
		}
		snapshot, er := e.observeFile(ctx, en.Token)
		if er != nil {
			return nil, er
		}
		if snapshot.FileData != desired {
			return nil, model.ErrUnknownResult
		}
		if er = e.confirm(ctx, journal.Job, snapshot); er != nil {
			return nil, er
		}
		return snapshot, nil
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
		verified, er := e.aiVerifiedPartial(ctx, en, journal)
		if er != nil {
			return nil, er
		}
		if !verified {
			return nil, model.ErrUnknownResult
		}
	}
	return struct {
		Job      model.JobID
		Verified int
	}{id, observed}, nil
}
