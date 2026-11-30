package syncer

import (
	"context"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/online"
	"github.com/rclone/rclone/internal/bridge/store"
)

func (e *Engine) resolveAINamespaceReceipt(ctx context.Context, id string) (proof model.AICompletedRecovery, err error) {
	err = e.withAIAdmission(ctx, func(ctx context.Context) error {
		if er := ctx.Err(); er != nil {
			return er
		}
		if er := e.check(ctx); er != nil {
			return er
		}
		if e.deps.AIRequestAllowed != nil {
			if er := e.deps.AIRequestAllowed(ctx, id); er != nil {
				return er
			}
		}
		var er error
		proof, er = e.store.ResolveAINamespaceRecovery(ctx, id, e.now())
		return er
	})
	return
}

func (e *Engine) admitAINamespaceObservation(ctx context.Context, req model.AIRecoveryRequest, fn func(context.Context) error) error {
	return e.withAIAdmission(ctx, func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.check(ctx); err != nil {
			return err
		}
		settings, err := e.aiSettings(ctx, req.Expected.Target.MountID)
		if err != nil {
			return err
		}
		if settings.Mode != "auto" || settings.PolicyRevision != req.Expected.PolicyRevision {
			return model.ErrVersionChanged
		}
		if e.deps.AIRequestAllowed != nil {
			if err = e.deps.AIRequestAllowed(ctx, req.ActionID); err != nil {
				return err
			}
		}
		if req.RecipeID != "" && e.deps.AIAllowedRules != nil {
			if err = e.deps.AIAllowedRules(ctx, []string{req.RecipeID}); err != nil {
				return err
			}
		}
		return fn(ctx)
	})
}

// This handler never invokes syncNamespace: that executor can dispatch an
// undispatched next step. Only the exact original mkdir rename is observed.
func (e *Engine) executeAINamespaceRecovery(ctx context.Context, req model.AIRecoveryRequest) (result model.AIActionResult, err error) {
	if req.Action.DescriptorID != "observe_pending_operation" || req.Action.DescriptorVersion != 1 || req.ActionHash != ai.RecoveryHash(req) || req.Action.Arguments.EntryID != req.Expected.Target.EntryID || req.Action.Arguments.Remote != "" || req.Action.Arguments.OperationID != "" {
		return result, model.ErrUnsupportedContent
	}
	if receipt, er := e.store.AIRecoveryReceipt(ctx, req.ActionID); er == nil {
		if !ai.RecoveryReceiptMatches(req, receipt) {
			return result, model.ErrVersionChanged
		}
		result, _, err = e.store.BeginAIRecovery(ctx, req)
		return
	}
	if prior, er := e.store.AIRecoveryIntent(ctx, req.ActionID); er == nil {
		if prior != req {
			return result, model.ErrVersionChanged
		}
		receipt, resolveErr := e.resolveAINamespaceReceipt(ctx, req.ActionID)
		err = resolveErr
		if err == nil {
			return model.AIActionResult{ActionID: req.ActionID, Outcome: "completed", EvidenceRefs: []string{receipt.VerificationHash}}, nil
		}
		if !errors.Is(err, model.ErrUnknownResult) {
			return result, err
		}
	} else if !errors.Is(er, store.ErrNotFound) {
		return result, er
	}
	capture, _, err := e.captureAI(ctx, req.Expected.Target)
	if err != nil {
		return result, err
	}
	if capture.Expected != req.Expected || req.FailureCause != capture.Failure.Cause {
		return result, model.ErrVersionChanged
	}
	if !capture.NamespaceObservation {
		return result, model.ErrUnsupportedContent
	}
	if until := ai.RetryAfterDeadline(capture.Failure); e.now().Before(until) {
		return model.AIActionResult{ActionID: req.ActionID, Outcome: "cooldown", RetryAt: until}, nil
	}
	err = e.admitAINamespaceObservation(ctx, req, func(ctx context.Context) error {
		var er error
		result, _, er = e.store.BeginAIRecovery(ctx, req)
		return er
	})
	if err != nil {
		return result, err
	}
	observation, err := e.store.PrepareAINamespaceObservation(ctx, req.ActionID, e.now())
	if err != nil {
		return result, err
	}
	items, err := e.namespaceList(ctx, observation.ParentToken)
	if err == nil {
		item, found, er := listedNamespaceResource(items, observation.Entry.Token, observation.Entry.Kind)
		err = er
		if err == nil && (!found || item.ParentToken != "" && item.ParentToken != observation.ParentToken || item.Name != observation.Name) {
			err = model.ErrUnknownResult
		}
	}
	if err == nil {
		var latest model.AICapture
		latest, _, err = e.captureAI(ctx, req.Expected.Target)
		if err == nil && latest.Expected != req.Expected {
			err = model.ErrVersionChanged
		}
	}
	if err == nil {
		var receipt model.AICompletedRecovery
		publishCtx, unlock, lockErr := e.entryLock(ctx, req.Expected.Target.EntryID)
		if lockErr != nil {
			err = lockErr
		} else {
			err = func() error {
				defer unlock()
				return e.admitAINamespaceObservation(publishCtx, req, func(ctx context.Context) error {
					var er error
					receipt, er = e.store.ConfirmAINamespaceObservation(ctx, observation, e.now())
					return er
				})
			}()
		}
		if err == nil {
			return model.AIActionResult{ActionID: req.ActionID, Outcome: "completed", EvidenceRefs: []string{receipt.VerificationHash}}, nil
		}
	}
	// The original executor or another reader may have completed this exact
	// operation while our list was in flight. Observe that proof before
	// classifying a changed capture as a stale task.
	if receipt, resolveErr := e.resolveAINamespaceReceipt(ctx, req.ActionID); resolveErr == nil {
		return model.AIActionResult{ActionID: req.ActionID, Outcome: "completed", EvidenceRefs: []string{receipt.VerificationHash}}, nil
	}
	result = model.AIActionResult{ActionID: req.ActionID, Outcome: "unknown", RetryAt: ai.RetryAfterDeadline(online.Capture(ctx, err, "list", "namespace_readback", "not_dispatched", e.now()))}
	if result.RetryAt.IsZero() {
		result.RetryAt = e.now().Add(30 * time.Second)
	}
	if saveErr := e.store.FinishAIRecovery(context.WithoutCancel(ctx), req.ActionID, result, nil); saveErr != nil {
		return result, saveErr
	}
	if errors.Is(err, model.ErrUnknownResult) {
		return result, nil
	}
	return result, err
}
