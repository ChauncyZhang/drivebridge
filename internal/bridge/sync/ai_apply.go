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
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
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
	input := mapping[candidate.TargetRef]
	desired, err := mapping.Restore(candidate.TargetRef, candidate.Body)
	if err != nil {
		if req.Response.Kind == "convert" {
			return validation, ai.FormatPreservationError(input.Masked, candidate.Body, err)
		}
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
		proof, er := codec.CheckTransform(input.Original, desired)
		if er != nil {
			return validation, ai.FormatPreservationError(input.Original, desired, er)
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
	if model.IsAIEvaluationFile(entry) && !capture.DraftEdited && settings.PolicyRevision == capture.Expected.PolicyRevision {
		base, hasBase := mapping["base"]
		local, hasLocal := mapping["local"]
		remote, hasRemote := mapping["remote"]
		if hasBase && hasLocal && hasRemote {
			settings.Endpoint, settings.Model, settings.SecretRef = "", "", ""
			digest := func(raw []byte) string {
				sum := sha256.Sum256(raw)
				return hex.EncodeToString(sum[:])
			}
			validation.EvaluationPlan = &model.AIEvaluationValidatedPlan{
				Autonomous:  settings.Mode == "auto",
				InputSHA256: capture.Expected.InputHash, ResponseSHA256: hashAIValue(req.Response), PolicySHA256: hashAIValue(settings),
				BaseSHA256: digest(base.Original), LocalSHA256: digest(local.Original), RemoteSHA256: digest(remote.Original),
			}
		}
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
	if prior, err := e.store.AIReceiptForApply(ctx, req); !errors.Is(err, store.ErrNotFound) {
		return prior, err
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
	// Another delivery of this same request may have been admitted while we
	// waited for the entry. Observe its durable result before recapturing.
	if prior, err := e.store.AIReceiptForApply(ctx, req); !errors.Is(err, store.ErrNotFound) {
		return prior, err
	}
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

type aiMutationDenied struct {
	code  string
	cause error
}

func (e *aiMutationDenied) Error() string { return e.cause.Error() }
func (e *aiMutationDenied) Unwrap() error { return e.cause }

func (e *Engine) pauseDeniedAIMutation(ctx context.Context, job model.Job, err error) bool {
	var denied *aiMutationDenied
	if !errors.As(err, &denied) {
		return false
	}
	e.pauseAIAdmission(context.WithoutCancel(ctx), job, denied.code)
	return true
}

func (e *Engine) admitAIMutation(ctx context.Context, job model.Job, fn func(context.Context) error) error {
	err := e.withAIMutationAdmission(ctx, job, fn)
	e.pauseDeniedAIMutation(ctx, job, err)
	return err
}

func (e *Engine) withAIMutationAdmission(ctx context.Context, job model.Job, fn func(context.Context) error) error {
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
		if err := e.checkAIMutationAdmission(ctx, job); err != nil {
			return err
		}
		return fn(ctx)
	})
}

func (e *Engine) checkAIMutationAdmission(ctx context.Context, job model.Job) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	request, canceled, err := e.store.AIJobRequest(ctx, job.ID)
	if err != nil {
		return err
	}
	if canceled {
		return &aiMutationDenied{"ai_canceled", model.ErrVersionChanged}
	}
	if request != "" && e.deps.AIRequestAllowed != nil {
		if err = e.deps.AIRequestAllowed(ctx, request); err != nil {
			return &aiMutationDenied{"ai_canceled", err}
		}
	}
	learned, err := e.checkAIBundle(ctx, job.Bundle)
	if err != nil {
		code := "ai_rule_unavailable"
		if errors.Is(err, model.ErrUnsupportedContent) {
			code = "ai_rule_quarantined"
		}
		return &aiMutationDenied{code, err}
	}
	current, err := e.store.Journal(ctx, job.ID)
	if err != nil {
		return err
	}
	if current.ResolutionOrigin == "learned_rule" {
		if e.deps.AISettings == nil {
			return model.ErrVersionChanged
		}
		settings, err := e.deps.AISettings(ctx)
		if err != nil {
			return err
		}
		if !ruleRetryEnabled(settings, jobTargetMount(e.store, ctx)) {
			return &aiMutationDenied{"ai_policy_changed", model.ErrVersionChanged}
		}
	}
	if current.ResolutionOrigin == "ai" || current.ResolutionOrigin == "ai_undo" {
		settings, err := e.aiSettings(ctx, jobTargetMount(e.store, ctx))
		if err != nil {
			// Disabled AI is a change in admission, not a content failure.
			if errors.Is(err, model.ErrUnsupportedContent) {
				err = model.ErrVersionChanged
			}
			return &aiMutationDenied{"ai_policy_changed", err}
		}
		if settings.Mode != "auto" || learned && !settings.UseLearnedRules || current.PolicyRevision != 0 && settings.PolicyRevision != current.PolicyRevision {
			return &aiMutationDenied{"ai_policy_changed", model.ErrVersionChanged}
		}
	}
	if learned {
		if e.deps.AISettings == nil {
			return model.ErrVersionChanged
		}
		settings, err := e.deps.AISettings(ctx)
		if err != nil {
			return err
		}
		if !settings.UseLearnedRules {
			return &aiMutationDenied{"ai_policy_changed", model.ErrVersionChanged}
		}
	}
	return nil
}

// Managed sources take the AI policy lock only through CLI launch. Recovery
// and response reads carry the original context without a launch rule.
func (e *Engine) dispatchMutation(ctx context.Context, job model.Job, fn func(context.Context) error) error {
	source := e.source
	if phased, ok := source.(phasedSource); ok {
		source = phased.Source
	}
	if _, managed := source.(cloudSource); managed {
		return fn(larkcli.WithCommandLaunchAdmission(ctx, func(ctx context.Context, start func() error) error {
			return e.withAIMutationAdmission(ctx, job, func(context.Context) error { return start() })
		}))
	}
	invoked := false
	err := e.withAIMutationAdmission(ctx, job, func(ctx context.Context) error {
		invoked = true
		return fn(ctx)
	})
	if !invoked && err != nil {
		return errors.Join(cloud.ErrNotDispatched, err)
	}
	return err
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
