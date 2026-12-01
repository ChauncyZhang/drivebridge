package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// CreateListRepairPlan belongs to the original job. The initial readback and
// original CreateOp remain immutable while the same job journals insertions.
type CreateListRepairPlan struct {
	Original      model.CreateOp   `json:"original"`
	Baseline      model.SnapshotID `json:"baseline"`
	Desired       model.BlobID     `json:"desired"`
	Steps         int              `json:"steps"`
	Policy        uint64           `json:"policy"`
	InitialPolicy uint64           `json:"initial_policy,omitempty"`
	FinalSnapshot model.SnapshotID `json:"final_snapshot,omitempty"`
}

func (s *Store) BeginCreateListRepair(ctx context.Context, original model.CreateOp, baseline model.SnapshotID, desired model.BlobID, steps int, policy uint64) (out CreateListRepairPlan, err error) {
	plan := CreateListRepairPlan{Original: original, Baseline: baseline, Desired: desired, Steps: steps, Policy: policy}
	if baseline == "" || desired == "" || desired == original.Input || steps < 1 || policy == 0 ||
		original.Kind != model.KindDocx || original.State != "bound" || original.Token == "" ||
		original.Revision == "" || original.Bundle.ID == "" || !original.NeedsAttention ||
		original.CheckReason != "content_mismatch" {
		return out, ErrInvalidState
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		r, er := jobTx(tx, original.JobID)
		if er != nil {
			return er
		}
		if r.CreateListRepair != nil {
			if *r.CreateListRepair != plan {
				return model.ErrVersionChanged
			}
			out = plan
			return nil
		}
		en, er := s.createListRepairEntryTx(tx, r, plan)
		if er != nil {
			return er
		}
		if r.Job.State != model.StatusBlocked || r.ErrorCode != "creation_needs_attention" ||
			len(r.Operations) != 0 || len(r.Results) != 0 || r.Job.Plan == "" || r.Desired != original.Input ||
			r.HumanResolution || r.ResolutionOrigin != "" {
			return ErrInvalidState
		}
		if er = requireCreateListPolicyTx(tx, policy); er != nil {
			return er
		}
		if er = s.checkBlob(desired); er != nil {
			return er
		}
		snap, er := readCreateListSnapshotTx(tx, plan, baseline)
		if er != nil {
			return er
		}
		if snap.Revision != original.Revision {
			return model.ErrVersionChanged
		}
		if er = put(tx, "recovery", string(r.Job.ID)+":"+string(baseline), recoveryRecord{JobID: r.Job.ID, SnapshotID: baseline}); er != nil {
			return er
		}
		r.CreateListRepair = &plan
		r.Desired = desired
		r.Job.State = model.StatusAwaitingVerification
		en.Desired = desired
		en.Status = r.Job.State
		if er = saveEntry(tx, en); er != nil {
			return er
		}
		if er = saveJob(tx, r); er != nil {
			return er
		}
		out = plan
		return nil
	})
	return
}

func (s *Store) AppendCreateListRepairStep(ctx context.Context, job model.JobID, plan CreateListRepairPlan, op model.Operation) error {
	return s.appendOperation(ctx, job, op, plan.Desired, &plan)
}

// ReauthorizeCreateListRepair keeps the original steps and promotes only a
// newer enabled policy for the same independently reread document checkpoint.
func (s *Store) ReauthorizeCreateListRepair(ctx context.Context, job model.JobID, plan CreateListRepairPlan, observed model.SnapshotID, policy uint64) error {
	if policy <= plan.Policy || observed == "" {
		return model.ErrVersionChanged
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, err := jobTx(tx, job)
		if err != nil {
			return err
		}
		if r.CreateListRepair == nil || *r.CreateListRepair != plan || r.Desired != plan.Desired {
			return model.ErrVersionChanged
		}
		entry, err := s.createListRepairEntryTx(tx, r, plan)
		if err != nil {
			return err
		}
		if err = requireCreateListPolicyTx(tx, policy); err != nil {
			return err
		}
		steps, last, err := createListRepairProgressTx(tx, r, plan)
		if err != nil {
			return err
		}
		if observed == last || plan.FinalSnapshot != "" && (last != plan.FinalSnapshot || steps != plan.Steps) {
			return model.ErrVersionChanged
		}
		before, err := readCreateListSnapshotTx(tx, plan, last)
		if err != nil {
			return err
		}
		after, err := readCreateListSnapshotTx(tx, plan, observed)
		if err != nil {
			return err
		}
		if before.Revision != after.Revision || before.XML != after.XML || before.BlockMap != after.BlockMap || before.Markdown != after.Markdown {
			return model.ErrVersionChanged
		}
		if plan.InitialPolicy == 0 {
			plan.InitialPolicy = plan.Policy
		}
		plan.Policy = policy
		r.CreateListRepair = &plan
		if r.Job.State == model.StatusBlocked && r.ErrorCode == "ai_policy_changed" {
			r.Job.State, r.ErrorCode = model.StatusAwaitingVerification, "creation_needs_attention"
			entry.Status = r.Job.State
			if err := saveEntry(tx, entry); err != nil {
				return err
			}
		}
		return saveJob(tx, r)
	})
}

// CheckCreateListRepairDispatch rechecks local ownership at CLI launch. Only
// the original rename may follow a sealed document repair.
func (s *Store) CheckCreateListRepairDispatch(ctx context.Context, job model.JobID) error {
	return s.view(ctx, func(tx *bolt.Tx) error {
		r, err := jobTx(tx, job)
		if err != nil {
			return err
		}
		if r.CreateListRepair == nil || r.Desired != r.CreateListRepair.Desired {
			return model.ErrVersionChanged
		}
		plan := *r.CreateListRepair
		if plan.FinalSnapshot != "" {
			current, err := createForJobTx(tx, job)
			if err != nil {
				return err
			}
			old := plan.Original
			if current.State != "bound" && current.State != "renaming" || current.ID != old.ID ||
				current.Token != old.Token || current.ParentToken != old.ParentToken || current.FinalName != old.FinalName ||
				current.TemporaryName != old.TemporaryName || current.Generation != old.Generation || current.Input != old.Input {
				return model.ErrVersionChanged
			}
			plan.Original = current
		}
		if _, err := s.createListRepairEntryTx(tx, r, plan); err != nil {
			return err
		}
		return requireCreateListPolicyTx(tx, plan.Policy)
	})
}

func (s *Store) checkCreateListStepTx(tx *bolt.Tx, r jobRecord, plan CreateListRepairPlan, op model.Operation) error {
	if r.CreateListRepair == nil || *r.CreateListRepair != plan || plan.FinalSnapshot != "" || r.Desired != plan.Desired {
		return model.ErrVersionChanged
	}
	if _, err := s.createListRepairEntryTx(tx, r, plan); err != nil {
		return err
	}
	complete, last, err := createListRepairProgressTx(tx, r, plan)
	if err != nil {
		return err
	}
	if complete >= plan.Steps {
		return ErrInvalidState
	}
	before, err := createListStepSnapshot(op)
	if err != nil {
		return err
	}
	if before != last {
		return model.ErrVersionChanged
	}
	return requireCreateListPolicyTx(tx, plan.Policy)
}

// SealCreateListRepair ratifies the caller's full write-readback verification.
// The normal executor still owns the original resource name and publication.
func (s *Store) SealCreateListRepair(ctx context.Context, job model.JobID, plan CreateListRepairPlan, final model.SnapshotID) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, err := jobTx(tx, job)
		if err != nil {
			return err
		}
		if final == "" || r.CreateListRepair == nil || plan.FinalSnapshot != "" || r.Desired != plan.Desired {
			return model.ErrVersionChanged
		}
		sealed := plan
		sealed.FinalSnapshot = final
		if *r.CreateListRepair == sealed {
			return nil
		}
		if *r.CreateListRepair != plan {
			return model.ErrVersionChanged
		}
		if _, err = s.createListRepairEntryTx(tx, r, plan); err != nil {
			return err
		}
		complete, last, err := createListRepairProgressTx(tx, r, plan)
		if err != nil {
			return err
		}
		if complete != plan.Steps || last != final {
			return ErrInvalidState
		}
		r.CreateListRepair = &sealed
		return saveJob(tx, r)
	})
}

func (s *Store) createListRepairEntryTx(tx *bolt.Tx, r jobRecord, plan CreateListRepairPlan) (model.Entry, error) {
	var en model.Entry
	op, err := createForJobTx(tx, r.Job.ID)
	if err != nil {
		return en, err
	}
	if op != plan.Original || r.Superseded || r.LocalReceipt || r.Job.EntryID != op.EntryID ||
		r.Job.Local != op.Input || r.Job.Bundle != op.Bundle || r.Job.Generation != op.Generation ||
		r.Job.BaseRemote != "" || r.Job.BaseLocal != "" || r.Online != nil && cancelPause(r.Online.PausedReason) {
		return en, model.ErrVersionChanged
	}
	en, err = entryTx(tx, r.Job.EntryID)
	if err != nil {
		return en, err
	}
	if en.Token != op.Token || en.Kind != op.Kind || en.MountID != s.scope.MountID || en.ProfileID != s.scope.ProfileID {
		return en, model.ErrIdentityChanged
	}
	if en.Generation != op.Generation || en.Local != op.Input || en.RemoteCheckpoint != "" || en.LocalCheckpoint != "" || en.FrozenBy != "" {
		return en, model.ErrVersionChanged
	}
	var meta Metadata
	if err = get(tx, "metadata", string(en.ID), &meta); err != nil {
		return en, err
	}
	if meta.Tombstone || meta.FuseSoftRemove != "" || meta.SafeSavePending != "" || meta.SafeSaveParked || managedEntryPending(tx, en.ID) {
		return en, model.ErrVersionChanged
	}
	parent, err := createParentTokenTx(tx, en.Remote)
	if err != nil {
		return en, err
	}
	if parent != op.ParentToken {
		return en, model.ErrVersionChanged
	}
	return en, nil
}

func requireCreateListPolicyTx(tx *bolt.Tx, policy uint64) error {
	var gate struct {
		Revision uint64
		Enabled  bool
	}
	if err := get(tx, "meta", "ai_policy", &gate); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if !gate.Enabled || gate.Revision != policy {
		return model.ErrVersionChanged
	}
	return nil
}

func createListStepSnapshot(op model.Operation) (model.SnapshotID, error) {
	var step struct {
		model.OperationPayload
		BeforeSnapshot model.SnapshotID `json:"before_snapshot"`
	}
	if err := json.Unmarshal(op.Payload, &step); err != nil || op.Kind != model.OperationBlockInsertAfter ||
		op.AfterBlockID == "" || op.BlockID != "" || op.Route == "" || op.CapabilityID == "" ||
		step.CreateListLoss == nil || step.XML == "" || step.ContextHash == "" || step.BeforeSnapshot == "" {
		return "", ErrIntegrity
	}
	return step.BeforeSnapshot, nil
}

func readCreateListSnapshotTx(tx *bolt.Tx, plan CreateListRepairPlan, id model.SnapshotID) (model.Snapshot, error) {
	var saved snapshotRecord
	if err := get(tx, "snapshots", string(id), &saved); err != nil {
		return model.Snapshot{}, err
	}
	sn := saved.Snapshot
	if sn.ID != id || sn.Token != plan.Original.Token || sn.Bundle != plan.Original.Bundle ||
		sn.XML == "" || sn.Markdown == "" || sn.BlockMap == "" || sn.FileData != "" {
		return model.Snapshot{}, ErrIntegrity
	}
	return sn, nil
}

func createListRepairProgressTx(tx *bolt.Tx, r jobRecord, plan CreateListRepairPlan) (int, model.SnapshotID, error) {
	last, err := readCreateListSnapshotTx(tx, plan, plan.Baseline)
	if err != nil {
		return 0, "", err
	}
	complete := 0
	for i, op := range r.Operations {
		before, err := createListStepSnapshot(op)
		if err != nil || before != last.ID {
			return 0, "", ErrIntegrity
		}
		raw, ok := r.Results[i]
		if !ok {
			return 0, "", model.ErrUnknownResult
		}
		var observed struct {
			AfterSnapshot model.SnapshotID `json:"after_snapshot"`
			NotDispatched bool             `json:"not_dispatched,omitempty"`
		}
		if json.Unmarshal(raw, &observed) != nil || observed.AfterSnapshot == "" {
			return 0, "", ErrIntegrity
		}
		if observed.NotDispatched {
			if observed.AfterSnapshot != last.ID {
				return 0, "", ErrIntegrity
			}
			continue
		}
		next, err := readCreateListSnapshotTx(tx, plan, observed.AfterSnapshot)
		if err != nil {
			return 0, "", err
		}
		var backup recoveryRecord
		if err = get(tx, "recovery", string(r.Job.ID)+":"+string(next.ID), &backup); err != nil {
			return 0, "", err
		}
		oldRev, oldErr := strconv.ParseUint(last.Revision, 10, 64)
		newRev, newErr := strconv.ParseUint(next.Revision, 10, 64)
		if oldErr != nil || newErr != nil || newRev <= oldRev || backup.JobID != r.Job.ID || backup.SnapshotID != next.ID {
			return 0, "", ErrIntegrity
		}
		last = next
		complete++
	}
	return complete, last.ID, nil
}
