package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// reconcileCreateListRepair observes the original accepted operation even when
// policy has since changed. A missing or partial effect remains unknown.
func (e *Engine) reconcileCreateListRepair(ctx context.Context, original model.CreateOp, journal store.JobJournal) error {
	plan := *journal.CreateListRepair
	if plan.Original != original || journal.Job.ID != original.JobID || journal.Desired != plan.Desired {
		return model.ErrVersionChanged
	}
	if plan.FinalSnapshot != "" {
		return nil
	}
	ctx = withAIBundle(ctx, original.Bundle)
	codec, err := e.codecForBundle(ctx, original.Bundle)
	if err != nil {
		return err
	}
	last := plan.Baseline
	complete := 0
	var freshlyObserved model.DocView
	for i, op := range journal.Operations {
		var step stepPayload
		if json.Unmarshal(op.Payload, &step) != nil || step.CreateListLoss == nil || step.BeforeSnapshot != last {
			return store.ErrIntegrity
		}
		if recorded, ok := journal.Results[i]; ok {
			var result stepResult
			if json.Unmarshal(recorded, &result) != nil || result.AfterSnapshot == "" {
				return store.ErrIntegrity
			}
			if result.NotDispatched {
				if result.AfterSnapshot != last {
					return store.ErrIntegrity
				}
				continue
			}
			last = result.AfterSnapshot
			complete++
			continue
		}
		if i != len(journal.Operations)-1 {
			return store.ErrIntegrity
		}
		before, view, err := e.loadDoc(ctx, last)
		if err != nil {
			return err
		}
		if before.Token != original.Token || before.Bundle != original.Bundle {
			return model.ErrIdentityChanged
		}
		actual, observed, err := e.fetchDocProjection(ctx, original.Token, view.ProjectionVersion)
		if err == nil && actual.Token == original.Token {
			err = codec.Verify(view, observed, op)
		} else if err == nil {
			err = model.ErrIdentityChanged
		}
		if err != nil {
			markErr := e.store.MarkUnknown(context.WithoutCancel(ctx), original.JobID)
			return errors.Join(model.ErrUnknownResult, err, markErr)
		}
		if err = e.check(ctx); err != nil {
			return err
		}
		if err = e.recordReadback(ctx, original.JobID, i, actual); err != nil {
			return err
		}
		freshlyObserved = observed
		last = actual.ID
		complete++
	}
	if complete != plan.Steps {
		return nil
	}
	if freshlyObserved.Revision == "" {
		_, stored, err := e.loadDoc(ctx, last)
		if err != nil {
			return err
		}
		actual, observed, err := e.fetchDocProjection(ctx, original.Token, stored.ProjectionVersion)
		if err != nil {
			return err
		}
		if actual.Token != original.Token || observed.Revision != stored.Revision ||
			!bytes.Equal(observed.XML, stored.XML) || !bytes.Equal(observed.ReferenceMap, stored.ReferenceMap) {
			return model.ErrVersionChanged
		}
		freshlyObserved = observed
	}
	desired, err := e.read(ctx, plan.Desired)
	if err != nil {
		return err
	}
	if !codec.Matches(desired, freshlyObserved) {
		return model.ErrUnknownResult
	}
	if err = e.check(ctx); err != nil {
		return err
	}
	return e.store.SealCreateListRepair(ctx, original.JobID, plan, last)
}
