package syncer

import (
	"bytes"
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"time"
)

// UndoAIPlan reverses only the AI delta through a three-way compensation.
func (e *Engine) UndoAIPlan(ctx context.Context, req model.AIUndoRequest) (model.AIApplyReceipt, error) {
	if prior, err := e.store.AIReceipt(ctx, req.RequestID); err == nil {
		if prior.OriginalRequestID != req.OriginalRequestID || prior.EntryID != req.Expected.Target.EntryID {
			return model.AIApplyReceipt{}, model.ErrVersionChanged
		}
		return prior, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return model.AIApplyReceipt{}, err
	}
	proof, err := e.CompletedAIRepair(ctx, req.OriginalRequestID)
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	if proof.Receipt.EntryID != req.Expected.Target.EntryID {
		return model.AIApplyReceipt{}, model.ErrIdentityChanged
	}
	original, err := e.store.AIOriginal(ctx, req.OriginalRequestID)
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	currentEntry, err := e.store.Entry(ctx, req.Expected.Target.EntryID)
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	if currentEntry.Token != original.Token || currentEntry.Kind != original.Kind || currentEntry.MountID != original.MountID {
		return model.AIApplyReceipt{}, model.ErrIdentityChanged
	}
	capture, mapping, err := e.captureAI(ctx, req.Expected.Target)
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	if capture.Expected != req.Expected || !capture.RemoteFresh || capture.Failure.Outcome == "dispatched_unconfirmed" {
		return model.AIApplyReceipt{}, model.ErrVersionChanged
	}
	originalInput, er := e.store.AIOriginalInput(ctx, req.OriginalRequestID)
	if er != nil {
		return model.AIApplyReceipt{}, er
	}
	before, _, err := e.readMergeBody(ctx, originalInput)
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	after, _, err := e.readMergeBody(ctx, model.BlobID(proof.OutputHash))
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	primary := "local"
	if capture.DraftEdited {
		primary = "draft"
	}
	local, ok := mapping[primary]
	if !ok {
		return model.AIApplyReceipt{}, store.ErrIntegrity
	}
	remote, ok := mapping["remote"]
	if !ok {
		return model.AIApplyReceipt{}, store.ErrIntegrity
	}
	ctx = withAIBundle(ctx, capture.Expected.Bundle)
	combined, reason, err := e.mergeText(ctx, after, local.Original, remote.Original)
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	if reason != "" {
		return model.AIApplyReceipt{}, model.ErrVersionChanged
	}
	// The confirmed output is the baseline for checking later edits. A
	// conversion also has a narrower, pre-merge result that isolates the
	// formatting delta from independent remote edits already reconciled.
	deltaAfter := after
	formatOutput, err := e.store.AIFormatOutput(ctx, req.OriginalRequestID)
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	if string(formatOutput) != proof.OutputHash {
		deltaAfter, _, err = e.readMergeBody(ctx, formatOutput)
		if err != nil {
			return model.AIApplyReceipt{}, err
		}
	}
	desired, reason, err := e.mergeText(ctx, deltaAfter, before, combined)
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	if reason != "" {
		return model.AIApplyReceipt{}, model.ErrVersionChanged
	}
	if original.Kind == model.KindDocx {
		codec, er := e.codecForBundle(ctx, capture.Expected.Bundle)
		if er != nil {
			return model.AIApplyReceipt{}, er
		}
		_, current, er := e.loadDoc(ctx, capture.RemoteSnapshot)
		if er != nil {
			return model.AIApplyReceipt{}, er
		}
		sim, er := codec.Simulate(desired, current, current)
		if er != nil {
			return model.AIApplyReceipt{}, er
		}
		for _, kind := range sim.Kinds {
			if _, er = e.bind(model.Operation{Kind: kind}); er != nil {
				return model.AIApplyReceipt{}, er
			}
		}
	}
	blob, err := e.store.PutBlob(ctx, bytes.NewReader(desired))
	if err != nil {
		return model.AIApplyReceipt{}, err
	}
	validation := model.AIValidation{ID: uuid.NewString(), UndoOf: req.OriginalRequestID, InputHash: capture.Expected.InputHash, CandidateHash: string(blob), Expected: capture.Expected, Desired: blob, DecisionHash: hashAIValue([]any{"undo", proof, req.Expected}), ProtectedHash: hashAIValue(capture.Protected), LossHash: hashAIValue("compensate original AI delta"), Valid: true, ExpiresAt: time.Now().Add(5 * time.Minute)}
	if err = e.store.SaveAIValidation(ctx, validation); err != nil {
		return model.AIApplyReceipt{}, err
	}
	return e.ApplyAIPlan(ctx, model.AIApplyRequest{RequestID: req.RequestID, ValidationID: validation.ID, CandidateHash: string(blob), Expected: req.Expected})
}
