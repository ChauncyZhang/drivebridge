package syncer

import (
	"context"
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// A partial document can continue only after every already-journaled operation
// has an independently verified original readback. Remaining steps stay owned
// by syncDoc; this function never plans or dispatches a mutation.
func (e *Engine) aiVerifiedPartial(ctx context.Context, en model.Entry, journal store.JobJournal) (bool, error) {
	if en.Kind != model.KindDocx || len(journal.Operations) == 0 || journal.Job.EntryID != en.ID || journal.Job.Generation != en.Generation {
		return false, nil
	}
	codec, err := e.codecForBundle(ctx, journal.Job.Bundle)
	if err != nil {
		return false, err
	}
	for i, op := range journal.Operations {
		var result stepResult
		var payload stepPayload
		if json.Unmarshal(journal.Results[i], &result) != nil || result.AfterSnapshot == "" || json.Unmarshal(op.Payload, &payload) != nil || payload.BeforeSnapshot == "" {
			return false, nil
		}
		for _, id := range []model.SnapshotID{payload.BeforeSnapshot, result.AfterSnapshot} {
			snapshot, er := e.store.VerifiedSnapshot(ctx, id)
			if er != nil {
				return false, er
			}
			if snapshot.Token != en.Token {
				return false, model.ErrIdentityChanged
			}
		}
		if result.NotDispatched {
			if result.AfterSnapshot != payload.BeforeSnapshot {
				return false, model.ErrUnknownResult
			}
			continue
		}
		_, before, er := e.loadDoc(ctx, payload.BeforeSnapshot)
		if er != nil {
			return false, er
		}
		_, after, er := e.loadDoc(ctx, result.AfterSnapshot)
		if er != nil {
			return false, er
		}
		if er = codec.Verify(before, after, op); er != nil {
			return false, er
		}
	}
	return true, nil
}
