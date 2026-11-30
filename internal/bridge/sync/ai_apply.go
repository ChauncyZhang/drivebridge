package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type aiBundleContextKey struct{}

func withAIBundle(ctx context.Context, ref model.AIBundleRef) context.Context {
	return context.WithValue(ctx, aiBundleContextKey{}, ref)
}
func (e *Engine) codecForContext(ctx context.Context) (*markdown.Codec, error) {
	ref, _ := ctx.Value(aiBundleContextKey{}).(model.AIBundleRef)
	return e.codecForBundle(ctx, ref)
}

func (e *Engine) ValidateAIPlan(ctx context.Context, req model.AIPlanRequest) (validation model.AIValidation, err error) {
	if req.Expected.Target.NamespaceID != "" {
		return validation, model.ErrUnsupportedContent
	}
	capture, mapping, err := e.captureAI(ctx, req.Expected.Target)
	if err != nil {
		return validation, err
	}
	if capture.Expected != req.Expected || !capture.PreCreate && (!capture.RemoteFresh || capture.RemoteSnapshot == "") {
		return validation, model.ErrVersionChanged
	}
	if capture.Failure.Outcome == "dispatched_unconfirmed" {
		return validation, model.ErrUnknownResult
	}
	if capture.PreCreate && req.Response.Kind != "convert" {
		return validation, model.ErrUnsupportedContent
	}
	settings, err := e.aiSettings(ctx, capture.Expected.Target.MountID)
	if err != nil {
		return validation, err
	}
	candidate, err := ai.ValidateProposal(capture, req.Response, settings)
	if err != nil {
		return validation, err
	}
	desired, err := mapping.Restore(candidate.TargetRef, candidate.Body)
	if err != nil {
		return validation, errors.Join(ai.ErrInvalidProposal, err)
	}
	entry, err := e.store.Entry(ctx, capture.Expected.Target.EntryID)
	if err != nil {
		return validation, err
	}
	losses := []string{}
	var converted model.BlobID
	if req.Response.Kind == "convert" {
		codec, er := e.codecForBundle(ctx, capture.Expected.Bundle)
		if er != nil {
			return validation, er
		}
		proof, er := codec.CheckTransform(mapping[candidate.TargetRef].Original, desired)
		if er != nil {
			return validation, &ai.ValidationError{Feedback: model.AIValidationFeedback{Code: "format_content_or_structure_not_preserved", Field: "patches[].replacement"}, Cause: errors.Join(ai.ErrInvalidProposal, er)}
		}
		losses = append(losses, proof.Losses...)
		converted, er = e.store.PutBlob(ctx, bytes.NewReader(desired))
		if er != nil {
			return validation, er
		}
		if !capture.PreCreate {
			base, hasBase := mapping["base"]
			remote, hasRemote := mapping["remote"]
			if !hasBase || !hasRemote {
				return validation, ai.ErrInvalidProposal
			}
			merged, reason, mergeErr := e.mergeText(withAIBundle(ctx, capture.Expected.Bundle), base.Original, desired, remote.Original)
			if mergeErr != nil {
				return validation, mergeErr
			}
			if reason != "" {
				return validation, model.ErrAIFormatNeedsMerge
			}
			desired = merged
		}
	}
	if req.Response.Kind == "merge" && entry.Kind == model.KindDocx {
		codec, er := e.codecForBundle(ctx, capture.Expected.Bundle)
		if er != nil {
			return validation, er
		}
		_, beforeErr := codec.Encode(mapping[candidate.TargetRef].Original)
		_, afterErr := codec.Encode(desired)
		if beforeErr != nil && afterErr == nil {
			losses = append(losses, "unsupported source presentation adapted while reconciling concurrent content")
		}
	}
	if capture.PreCreate {
		codec, er := e.codecForBundle(ctx, capture.Expected.Bundle)
		if er != nil {
			return validation, er
		}
		xml, er := codec.Encode(desired)
		if er != nil {
			return validation, er
		}
		view, er := codec.Decode(xml, "pre-create-validation", markdown.Options{})
		if er != nil || !codec.Matches(desired, view) {
			return validation, model.ErrUnsupportedContent
		}
	}
	if entry.Kind == model.KindDocx && !capture.PreCreate {
		codec, er := e.codecForBundle(ctx, capture.Expected.Bundle)
		if er != nil {
			return validation, er
		}

		_, current, er := e.loadDoc(ctx, capture.RemoteSnapshot)
		if er != nil {
			return validation, er
		}
		simulation, er := codec.Simulate(desired, current, current)
		if er != nil {
			return validation, er
		}
		if !simulation.Converged {
			return validation, model.ErrUnsupportedContent
		}
		for _, kind := range simulation.Kinds {
			if _, er = e.bind(model.Operation{Kind: kind}); er != nil {
				return validation, er
			}
		}
	}
	if len(desired) > markdown.MaxMarkdownBytes {
		return validation, model.ErrUnsupportedContent
	}
	blob, err := e.store.PutBlob(ctx, bytes.NewReader(desired))
	if err != nil {
		return validation, err
	}
	validation = model.AIValidation{Converted: converted, ID: uuid.NewString(), Expected: capture.Expected, InputHash: capture.Expected.InputHash, CandidateHash: string(blob), DecisionHash: candidate.DecisionHash, ProtectedHash: hashAIValue(capture.Protected), LossHash: hashAIValue(req.Response.Decisions), Desired: blob, Valid: true, ExpiresAt: time.Now().UTC().Add(5 * time.Minute)}
	validation.Phase = "existing"
	if capture.PreCreate {
		validation.Phase = "pre_create"
	}
	validation.Losses = losses
	validation.LossHash = hashAIValue(losses)
	if err = e.store.SaveAIValidation(ctx, validation); err != nil {
		return validation, err
	}
	return validation, nil
}
func hashAIValue(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (e *Engine) ApplyAIPlan(ctx context.Context, req model.AIApplyRequest) (receipt model.AIApplyReceipt, err error) {
	if prior, er := e.store.AIReceipt(ctx, req.RequestID); er == nil {
		if prior.CandidateHash != req.CandidateHash || prior.EntryID != req.Expected.Target.EntryID {
			return receipt, model.ErrVersionChanged
		}
		return prior, nil
	} else if !errors.Is(er, store.ErrNotFound) {
		return receipt, er
	}
	if e.deps.ShouldSync != nil {
		allowed, er := e.deps.ShouldSync(ctx, req.Expected.Target.EntryID)
		if er != nil {
			return receipt, er
		}
		if !allowed {
			return receipt, store.ErrBusy
		}
	}
	if err = e.check(ctx); err != nil {
		return receipt, err
	}
	ctx, unlock, err := e.entryLock(ctx, req.Expected.Target.EntryID)
	if err != nil {
		return receipt, err
	}
	defer unlock()
	capture, _, err := e.captureAI(ctx, req.Expected.Target)
	if err != nil {
		return receipt, err
	}
	if capture.Expected != req.Expected || !capture.PreCreate && !capture.RemoteFresh {
		return receipt, model.ErrVersionChanged
	}
	var remote model.Snapshot
	if !capture.PreCreate {
		remote, err = e.store.Snapshot(ctx, capture.RemoteSnapshot)
		if err != nil {
			return receipt, err
		}
	}
	err = e.withAIAdmission(ctx, func(ctx context.Context) error {
		if e.deps.AIRequestAllowed != nil {
			if er := e.deps.AIRequestAllowed(ctx, req.RequestID); er != nil {
				return er
			}
		}
		settings, er := e.aiSettings(ctx, req.Expected.Target.MountID)
		if er != nil {
			return er
		}
		if settings.Mode != "auto" || settings.PolicyRevision != req.Expected.PolicyRevision {
			return model.ErrVersionChanged
		}
		if er = e.store.SetAIPolicy(ctx, settings.PolicyRevision, true); er != nil {
			return er
		}
		receipt, er = e.store.StageAI(ctx, model.AIStageRequest{Apply: req, Remote: remote, Bundle: req.Expected.Bundle})
		return er
	})
	if err != nil {
		return receipt, err
	}
	e.dispatchMu.RLock()
	dispatcher := e.dispatcher
	e.dispatchMu.RUnlock()
	if dispatcher != nil {
		_ = dispatcher.manual(ctx, receipt.EntryID, receipt.Generation)
	}
	return receipt, nil
}
func (e *Engine) withAIAdmission(ctx context.Context, fn func(context.Context) error) error {
	ctx, admission, err := e.store.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer admission()
	if e.deps.AIAdmission != nil {
		return e.deps.AIAdmission(ctx, func() error { return fn(ctx) })
	}
	return fn(ctx)
}
func (e *Engine) admitAIMutation(ctx context.Context, job model.Job, fn func(context.Context) error) error {
	ctx, admission, err := e.store.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer admission()
	journal, err := e.store.Journal(ctx, job.ID)
	if err != nil {
		return err
	}
	if job.Bundle.ID == "" && journal.ResolutionOrigin == "" {
		return fn(ctx)
	}
	return e.withAIAdmission(ctx, func(ctx context.Context) error {
		request, canceled, er := e.store.AIJobRequest(ctx, job.ID)
		if er != nil {
			return er
		}
		if canceled {
			e.pauseAIAdmission(ctx, job, "ai_canceled")
			return model.ErrVersionChanged
		}
		if request != "" && e.deps.AIRequestAllowed != nil {
			if er = e.deps.AIRequestAllowed(ctx, request); er != nil {
				e.pauseAIAdmission(ctx, job, "ai_canceled")
				return er
			}
		}
		learned, er := e.checkAIBundle(ctx, job.Bundle)
		if er != nil {
			code := "ai_rule_unavailable"
			if errors.Is(er, model.ErrUnsupportedContent) {
				code = "ai_rule_quarantined"
			}
			e.pauseAIAdmission(ctx, job, code)
			return er
		}
		current, er := e.store.Journal(ctx, job.ID)
		if er != nil {
			return er
		}
		if current.ResolutionOrigin == "learned_rule" {
			if e.deps.AISettings == nil {
				return model.ErrVersionChanged
			}
			settings, policyErr := e.deps.AISettings(ctx)
			if policyErr != nil {
				return policyErr
			}
			if !ruleRetryEnabled(settings, jobTargetMount(e.store, ctx)) {
				e.pauseAIAdmission(ctx, job, "ai_policy_changed")
				return model.ErrVersionChanged
			}
		}
		if current.ResolutionOrigin == "ai" || current.ResolutionOrigin == "ai_undo" {
			s, er := e.aiSettings(ctx, jobTargetMount(e.store, ctx))
			if er != nil {
				e.pauseAIAdmission(ctx, job, "ai_policy_changed")
				// Disabled AI is an admission change. Returning the capture
				// capability error here misclassifies valid accepted bytes as
				// unsupported content and incorrectly requests conversion.
				if errors.Is(er, model.ErrUnsupportedContent) {
					return model.ErrVersionChanged
				}
				return er
			}
			if s.Mode != "auto" || learned && !s.UseLearnedRules || current.PolicyRevision != 0 && s.PolicyRevision != current.PolicyRevision {
				e.pauseAIAdmission(ctx, job, "ai_policy_changed")
				return model.ErrVersionChanged
			}
		}
		if learned {
			if e.deps.AISettings == nil {
				return model.ErrVersionChanged
			}
			settings, er := e.deps.AISettings(ctx)
			if er != nil {
				return er
			}
			if !settings.UseLearnedRules {
				e.pauseAIAdmission(ctx, job, "ai_policy_changed")
				return model.ErrVersionChanged
			}
		}
		return fn(ctx)
	})
}
func jobTargetMount(s *store.Store, ctx context.Context) model.MountID {
	scope, err := s.Scope(ctx)
	if err != nil {
		return ""
	}
	return scope.MountID
}

func (e *Engine) CompletedAIRepair(ctx context.Context, requestID string) (model.AICompletedRepair, error) {
	receipt, err := e.store.AIReceipt(ctx, requestID)
	if errors.Is(err, store.ErrNotFound) {
		return model.AICompletedRepair{}, model.ErrAIReceiptAbsent
	}
	if err != nil {
		return model.AICompletedRepair{}, err
	}
	journal, err := e.store.Journal(ctx, receipt.JobID)
	if err != nil {
		return model.AICompletedRepair{}, err
	}
	if journal.Superseded {
		return model.AICompletedRepair{}, model.ErrVersionChanged
	}
	if journal.Job.State == model.StatusBlocked || journal.Job.State == model.StatusPaused || journal.Job.State == model.StatusConflict {
		return model.AICompletedRepair{}, model.ErrAIJobBlocked
	}
	if journal.Job.State != model.StatusSynced || journal.ConfirmedSnapshot == "" {
		return model.AICompletedRepair{}, model.ErrUnknownResult
	}
	validation, err := e.store.AIValidation(ctx, receipt.ValidationID)
	if err != nil {
		return model.AICompletedRepair{}, err
	}
	return model.AICompletedRepair{Receipt: receipt, FinalSnapshot: journal.ConfirmedSnapshot, InputHash: validation.InputHash, OutputHash: receipt.CandidateHash, ValidationHash: hashAIValue(validation)}, nil
}
