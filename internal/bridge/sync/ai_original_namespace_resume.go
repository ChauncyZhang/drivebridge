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

// ResumeOriginalNamespaceReceipt can only observe a previously accepted exact
// namespace request. It never enters the namespace or recovery executors.
func (e *Engine) ResumeOriginalNamespaceReceipt(ctx context.Context, req model.AIRecoveryRequest) (proof model.AICompletedRecovery, err error) {
	proof, err = e.store.ConfirmedAINamespaceReceipt(ctx, req)
	if !errors.Is(err, model.ErrUnknownResult) {
		return
	}
	var observed store.AINamespaceObservation
	err = e.admitAINamespaceObservation(ctx, req, func(admitted context.Context) error {
		var err error
		proof, err = e.store.ResolveAINamespaceRecovery(admitted, req.ActionID, e.now())
		if !errors.Is(err, model.ErrUnknownResult) {
			return err
		}
		observed, err = e.store.PrepareAINamespaceObservation(admitted, req.ActionID, e.now())
		if err != nil {
			return err
		}
		return e.originalNamespaceReadAllowed(admitted, req, observed)
	})
	if err != nil || proof.ActionID != "" {
		return
	}
	items, readErr := e.namespaceList(ctx, observed.ParentToken)
	if readErr == nil {
		item, found, err := listedNamespaceResource(items, observed.Entry.Token, observed.Entry.Kind)
		readErr = err
		if readErr == nil && (!found || item.ParentToken != "" && item.ParentToken != observed.ParentToken || item.Name != observed.Name) {
			readErr = model.ErrUnknownResult
		}
	}
	if readErr != nil {
		retryAt := ai.RetryAfterDeadline(online.Capture(ctx, readErr, "mkdir", "namespace_verify", "dispatched_unconfirmed", e.now()))
		if retryAt.IsZero() {
			retryAt = e.now().Add(30 * time.Second)
		}
		err = e.admitAINamespaceObservation(ctx, req, func(admitted context.Context) error {
			return e.store.FinishAIRecovery(admitted, req.ActionID, model.AIActionResult{
				ActionID: req.ActionID, Outcome: "unknown", RetryAt: retryAt,
			}, nil)
		})
		return proof, errors.Join(readErr, err)
	}
	publishCtx, unlock, err := e.entryLock(ctx, observed.Entry.ID)
	if err != nil {
		return proof, err
	}
	defer unlock()
	err = e.admitAINamespaceObservation(publishCtx, req, func(admitted context.Context) error {
		if err := e.originalNamespaceReadAllowed(admitted, req, observed); err != nil {
			return err
		}
		var err error
		proof, err = e.store.ConfirmAINamespaceObservation(admitted, observed, e.now())
		return err
	})
	return
}

func (e *Engine) originalNamespaceReadAllowed(ctx context.Context, req model.AIRecoveryRequest, observed store.AINamespaceObservation) error {
	work, err := e.store.NamespaceJournal(ctx, req.Expected.Target.NamespaceID)
	if err != nil {
		return err
	}
	return e.namespaceObservationAllowed(ctx, work, observed.Entry)
}
