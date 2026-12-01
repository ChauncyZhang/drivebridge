package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

func (e *Engine) readSealedCreateListRepair(ctx context.Context, plan store.CreateListRepairPlan) (model.Snapshot, error) {
	var empty model.Snapshot
	if plan.FinalSnapshot == "" {
		return empty, model.ErrUnknownResult
	}
	snapshot, sealed, err := e.loadDoc(ctx, plan.FinalSnapshot)
	if err != nil {
		return empty, err
	}
	if snapshot.Token != plan.Original.Token || snapshot.Bundle != plan.Original.Bundle {
		return empty, store.ErrIntegrity
	}
	current, observed, err := e.fetchDocProjection(ctx, snapshot.Token, sealed.ProjectionVersion)
	if err != nil {
		return empty, err
	}
	if current.Token != snapshot.Token || !markdown.SameCreateRepairBody(sealed, observed) {
		return empty, errors.Join(model.ErrUnknownResult, errCreationContentMismatch)
	}
	return current, e.check(ctx)
}

// The original executor only observes an already-dispatched rename. It can
// finish the original job after policy revocation if the final name is visible.
func (e *Engine) reconcileCreateListRepairRename(ctx context.Context, job model.Job) error {
	if due, err := e.store.JobOnlineDue(ctx, job.ID, e.now()); err != nil || !due {
		return err
	}
	entry, err := e.store.Entry(ctx, job.EntryID)
	if err != nil {
		return err
	}
	entry, err = e.create(ctx, job, entry)
	if err != nil {
		return err
	}
	return e.syncDoc(ctx, job, entry)
}

func (e *Engine) createListRepairPolicy(ctx context.Context, revision uint64) bool {
	settings, err := e.aiSettings(ctx, jobTargetMount(e.store, ctx))
	return err == nil && settings.Mode == "auto" && settings.PolicyRevision == revision
}

func (e *Engine) authorizeCurrentCreateListRepair(ctx context.Context, plan store.CreateListRepairPlan, observed model.SnapshotID, policy uint64) (store.CreateListRepairPlan, error) {
	err := e.withAIAdmission(ctx, func(ctx context.Context) error {
		if !e.createListRepairPolicy(ctx, policy) {
			return model.ErrVersionChanged
		}
		if err := e.check(ctx); err != nil {
			return err
		}
		if err := e.store.SetAIPolicy(ctx, policy, true); err != nil {
			return err
		}
		return e.store.ReauthorizeCreateListRepair(ctx, plan.Original.JobID, plan, observed, policy)
	})
	if err != nil {
		return plan, err
	}
	current, err := e.store.Journal(ctx, plan.Original.JobID)
	if err != nil {
		return plan, err
	}
	if current.CreateListRepair == nil || current.CreateListRepair.Policy != policy {
		return plan, model.ErrVersionChanged
	}
	return *current.CreateListRepair, nil
}

func (e *Engine) recheckCreateListRepairSnapshot(ctx context.Context, plan store.CreateListRepairPlan, id model.SnapshotID) (model.Snapshot, model.DocView, error) {
	_, prior, err := e.loadDoc(ctx, id)
	if err != nil {
		return model.Snapshot{}, prior, err
	}
	seen, observed, err := e.fetchDocProjection(ctx, plan.Original.Token, prior.ProjectionVersion)
	if err != nil {
		return seen, prior, err
	}
	if seen.Token != plan.Original.Token || observed.Revision != prior.Revision ||
		!bytes.Equal(observed.XML, prior.XML) || !bytes.Equal(observed.ReferenceMap, prior.ReferenceMap) {
		return seen, prior, model.ErrVersionChanged
	}
	return seen, prior, nil
}

func (e *Engine) reauthorizeCreateListRepairRename(ctx context.Context, plan store.CreateListRepairPlan) (bool, error) {
	settings, err := e.aiSettings(ctx, jobTargetMount(e.store, ctx))
	if err != nil || settings.Mode != "auto" || settings.PolicyRevision <= plan.Policy {
		return false, nil
	}
	if due, err := e.store.JobOnlineDue(ctx, plan.Original.JobID, e.now()); err != nil || !due {
		return false, err
	}
	if err := e.confirmCreateListRepairParent(ctx, plan.Original, false); err != nil {
		return false, err
	}
	seen, _, err := e.recheckCreateListRepairSnapshot(ctx, plan, plan.FinalSnapshot)
	if err != nil {
		return false, err
	}
	_, err = e.authorizeCurrentCreateListRepair(ctx, plan, seen.ID, settings.PolicyRevision)
	return err == nil, err
}

func (e *Engine) startCreateListRepair(ctx context.Context, original model.CreateOp) (bool, error) {
	settings, err := e.aiSettings(ctx, jobTargetMount(e.store, ctx))
	if err != nil || settings.Mode != "auto" || settings.PolicyRevision == 0 || original.Bundle.ID == "" || e.now().Before(original.NextCheckAt) {
		return false, nil
	}
	if _, err := e.bind(model.Operation{Kind: model.OperationBlockInsertAfter}); err != nil {
		return false, nil
	}
	ctx = withAIBundle(ctx, original.Bundle)
	codec, err := e.codecForBundle(ctx, original.Bundle)
	if err != nil {
		return true, err
	}
	input, err := e.read(ctx, original.Input)
	if err != nil {
		return true, err
	}
	observation, err := ObserveCreation(ctx, e.source, original, input, codec)
	if err != nil && !errors.Is(err, errCreationContentMismatch) {
		return true, err
	}
	proof := observation.listLoss
	if proof == nil {
		return true, nil
	}
	baseline, view, err := e.saveDoc(ctx, observation.lossDocument)
	if err != nil {
		return true, err
	}
	// Admit the first shape before moving the paused original task into repair.
	if _, err = codec.PlanCreateLossInsertion(view, proof.Insertions[0]); err != nil {
		return true, err
	}
	desired, err := e.store.PutBlob(ctx, bytes.NewReader(proof.Desired))
	if err != nil {
		return true, err
	}
	err = e.withAIAdmission(ctx, func(ctx context.Context) error {
		if err := e.check(ctx); err != nil {
			return err
		}
		if !e.createListRepairPolicy(ctx, settings.PolicyRevision) {
			return model.ErrVersionChanged
		}
		if err := e.store.SetAIPolicy(ctx, settings.PolicyRevision, true); err != nil {
			return err
		}
		_, err := e.store.BeginCreateListRepair(ctx, original, baseline.ID, desired, len(proof.Insertions), settings.PolicyRevision)
		return err
	})
	if err != nil {
		return true, err
	}
	journal, err := e.store.Journal(ctx, original.JobID)
	if err != nil {
		return true, err
	}
	return true, e.advanceCreateListRepair(ctx, original, journal)
}

func (e *Engine) confirmCreateListRepairParent(ctx context.Context, original model.CreateOp, final bool) error {
	items, err := readCreationParent(ctx, e.source, original.ParentToken)
	if err != nil {
		if errors.Is(err, larkcli.ErrProtocol) {
			return errors.Join(model.ErrIdentityChanged, err)
		}
		return err
	}
	originalFound := false
	for _, item := range items {
		if item.Token == original.Token {
			originalFound = item.Type == string(original.Kind) && (item.Name == original.FinalName || !final && item.Name == original.TemporaryName)
		} else if item.Name == original.TemporaryName || item.Name == original.FinalName {
			return model.ErrVersionChanged
		}
	}
	if !originalFound {
		return model.ErrIdentityChanged
	}
	return nil
}

func (e *Engine) advanceCreateListRepair(ctx context.Context, original model.CreateOp, journal store.JobJournal) error {
	if err := e.reconcileCreateListRepair(ctx, original, journal); err != nil {
		return err
	}
	current, err := e.store.Journal(ctx, original.JobID)
	if err != nil {
		return err
	}
	plan := current.CreateListRepair
	if plan == nil || plan.FinalSnapshot != "" {
		return nil
	}
	settings, err := e.aiSettings(ctx, jobTargetMount(e.store, ctx))
	if err != nil || settings.Mode != "auto" || settings.PolicyRevision < plan.Policy {
		return nil
	}
	if ready, err := e.store.JobOnlineDue(ctx, original.JobID, e.now()); err != nil || !ready || !e.retryReady(original.JobID) {
		return err
	}
	if err := e.confirmCreateListRepairParent(ctx, original, false); err != nil {
		return err
	}
	ctx = withAIBundle(ctx, original.Bundle)
	codec, err := e.codecForBundle(ctx, original.Bundle)
	if err != nil {
		return err
	}
	last := plan.Baseline
	complete := 0
	for i := range current.Operations {
		var result stepResult
		if json.Unmarshal(current.Results[i], &result) != nil {
			return model.ErrUnknownResult
		}
		if !result.NotDispatched {
			last = result.AfterSnapshot
			complete++
		}
	}
	_, initial, err := e.loadDoc(ctx, plan.Baseline)
	if err != nil {
		return err
	}
	source, err := e.read(ctx, original.Input)
	if err != nil {
		return err
	}
	proof, err := codec.ProveCreateListLoss(source, initial, initial)
	if err != nil || len(proof.Insertions) != plan.Steps || complete >= plan.Steps {
		return errors.Join(store.ErrIntegrity, err)
	}
	desired, err := e.read(ctx, plan.Desired)
	if err != nil || !bytes.Equal(desired, proof.Desired) {
		return errors.Join(store.ErrIntegrity, err)
	}
	sn, before, err := e.recheckCreateListRepairSnapshot(ctx, *plan, last)
	if err != nil {
		return err
	}
	if settings.PolicyRevision > plan.Policy {
		newPlan, err := e.authorizeCurrentCreateListRepair(ctx, *plan, sn.ID, settings.PolicyRevision)
		if err != nil {
			return err
		}
		plan = &newPlan
	}
	step, err := codec.PlanCreateLossInsertion(before, proof.Insertions[complete])
	if err != nil {
		return err
	}
	step, err = e.bind(step)
	if err != nil {
		return err
	}
	var payload model.OperationPayload
	if json.Unmarshal(step.Payload, &payload) != nil {
		return store.ErrIntegrity
	}
	step.Payload, err = json.Marshal(stepPayload{OperationPayload: payload, BeforeSnapshot: last})
	if err != nil {
		return err
	}
	job := current.Job
	if err = e.withAIMutationAdmission(ctx, job, func(ctx context.Context) error {
		return e.store.AppendCreateListRepairStep(ctx, job.ID, *plan, step)
	}); err != nil {
		return err
	}
	applyErr := e.dispatchMutation(ctx, job, func(ctx context.Context) error {
		_, err := e.source.ApplyDoc(ctx, original.Token, before.Revision, []model.Operation{step})
		return err
	})
	if errors.Is(applyErr, cloud.ErrNotDispatched) {
		result, _ := json.Marshal(stepResult{AfterSnapshot: last, NotDispatched: true})
		return errors.Join(applyErr, e.store.RecordOperation(context.WithoutCancel(ctx), job.ID, len(current.Operations), result))
	}
	launched, err := e.store.Journal(ctx, job.ID)
	if err != nil {
		return errors.Join(applyErr, err)
	}
	if err := e.reconcileCreateListRepair(ctx, original, launched); err != nil {
		return errors.Join(applyErr, err)
	}
	return nil
}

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
