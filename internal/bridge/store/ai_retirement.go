package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) CompletedAIRepair(ctx context.Context, id string) (out model.AICompletedRepair, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var receipt model.AIApplyReceipt
		if err := get(tx, "ai_receipts", id, &receipt); err != nil {
			if err == ErrNotFound {
				return model.ErrAIReceiptAbsent
			}
			return err
		}
		row, err := completedAIRepairTx(tx, receipt)
		out = row.Proof
		return err
	})
	return
}

func completedAIRepairTx(tx *bolt.Tx, receipt model.AIApplyReceipt) (model.AIRetiredRepair, error) {
	var out model.AIRetiredRepair
	journal, err := jobTx(tx, receipt.JobID)
	if err != nil {
		return out, err
	}
	if journal.Superseded {
		return out, model.ErrVersionChanged
	}
	switch journal.Job.State {
	case model.StatusBlocked, model.StatusPaused, model.StatusConflict:
		return out, model.ErrAIJobBlocked
	case model.StatusSynced:
		if journal.ConfirmedSnapshot == "" {
			return out, model.ErrUnknownResult
		}
	default:
		return out, model.ErrUnknownResult
	}
	var validation model.AIValidation
	if err := get(tx, "ai_validations", receipt.ValidationID, &validation); err != nil {
		return out, err
	}
	out.Request = model.AIApplyRequest{RequestID: receipt.RequestID, ValidationID: receipt.ValidationID,
		CandidateHash: receipt.CandidateHash, Expected: validation.Expected}
	out.Proof = model.AICompletedRepair{Receipt: receipt, FinalSnapshot: journal.ConfirmedSnapshot,
		InputHash: validation.InputHash, OutputHash: receipt.CandidateHash, ValidationHash: hashAIFailure(validation)}
	return out, nil
}

// AIRetirementEvidence projects only independently completed AI operations.
// Unresolved accepted requests still need the original Store and its references.
func (s *Store) AIRetirementEvidence(ctx context.Context) (model.AIRetirementEvidence, error) {
	return s.aiRetirementEvidence(ctx, s.VerifiedSnapshot)
}

func (s *Store) aiRetirementEvidence(ctx context.Context, verifySnapshot func(context.Context, model.SnapshotID) (model.Snapshot, error)) (out model.AIRetirementEvidence, err error) {
	snapshots := map[model.SnapshotID]string{}
	var revision int
	err = s.view(ctx, func(tx *bolt.Tx) error {
		revision = tx.ID()
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		present, err := aiInventoryTx(tx)
		if err != nil {
			return err
		}
		if !present {
			return ErrIntegrity
		}
		if err := tx.Bucket([]byte("ai_receipts")).ForEach(func(key, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var receipt model.AIApplyReceipt
			if json.Unmarshal(raw, &receipt) != nil || receipt.RequestID != string(key) {
				return ErrIntegrity
			}
			row, err := completedAIRepairTx(tx, receipt)
			if err != nil {
				return err
			}
			out.Repairs = append(out.Repairs, row)
			return nil
		}); err != nil {
			return err
		}
		rules, err := s.confirmedAIRuleResolutionsTx(ctx, tx)
		if err != nil {
			return err
		}
		slices.SortFunc(rules, func(a, b model.AIRuleResolution) int { return cmp.Compare(a.Candidate.JobID, b.Candidate.JobID) })
		for i, rule := range rules {
			c := rule.Candidate
			if !canonicalUUID(string(c.JobID)) || !canonicalUUID(string(c.EntryID)) || !canonicalUUID(string(rule.FinalSnapshot)) ||
				c.Generation == 0 || !blobName.MatchString(string(c.Local)) || !validBundle(c.To) ||
				c.From != (model.AIBundleRef{}) && !validBundle(c.From) || i > 0 && rules[i-1].Candidate.JobID == c.JobID {
				return ErrIntegrity
			}
			var record snapshotRecord
			if err := get(tx, "snapshots", string(rule.FinalSnapshot), &record); err != nil {
				return err
			}
			if record.Snapshot.ID != rule.FinalSnapshot || record.Snapshot.Token == "" || record.Snapshot.ContentBlob() == "" {
				return ErrIntegrity
			}
			snapshots[rule.FinalSnapshot] = hashAIFailure(record.Snapshot)
			out.Rules = append(out.Rules, rule)
		}
		return tx.Bucket([]byte("ai_recovery_receipts")).ForEach(func(key, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var record aiRecoveryRecord
			if json.Unmarshal(raw, &record) != nil || record.Request.ActionID != string(key) || record.Result.ActionID != string(key) {
				return ErrIntegrity
			}
			if record.Completed == nil {
				return model.ErrUnknownResult
			}
			if record.Result.Outcome != "completed" || record.Request.Expected.Target.NamespaceID != "" && record.NamespaceBinding == "" {
				return ErrIntegrity
			}
			row := model.AIRetiredRecovery{Request: record.Request, Proof: *record.Completed}
			completion, err := retiredRecoveryCompletionTx(tx, record)
			if err != nil {
				return err
			}
			row.TargetCompletion = completion
			if completion != nil && completion.SnapshotID != "" {
				snapshots[completion.SnapshotID] = completion.EvidenceHash
			}
			out.Recoveries = append(out.Recoveries, row)
			return nil
		})
	})
	if err != nil || len(snapshots) == 0 {
		return
	}
	for id, digest := range snapshots {
		current, verifyErr := verifySnapshot(ctx, id)
		if verifyErr != nil {
			return out, verifyErr
		}
		if hashAIFailure(current) != digest {
			return out, model.ErrVersionChanged
		}
	}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		if tx.ID() != revision {
			return model.ErrVersionChanged
		}
		return nil
	})
	return
}

func retiredRecoveryCompletionTx(tx *bolt.Tx, record aiRecoveryRecord) (*model.AIRetiredRecoveryCompletion, error) {
	request := record.Request
	if request.Expected.Target.NamespaceID != "" {
		return nil, nil
	}
	var completion model.AIRetiredRecoveryCompletion
	var err error
	switch {
	case request.Action.DescriptorID == "refresh_directory":
		completion.Kind = "directory"
		completion.EvidenceHash, _, err = aiDirectoryRecoveryEffectTx(tx, request.ActionID, record)
	case aiJobRecoveryDescriptor(request.Action.DescriptorID):
		var snapshot model.Snapshot
		snapshot, _, err = retiredVerifiedAIJobTx(tx, record)
		completion = model.AIRetiredRecoveryCompletion{Kind: "job", SnapshotID: snapshot.ID, EvidenceHash: hashAIFailure(snapshot)}
	default:
		return nil, nil
	}
	if errors.Is(err, model.ErrUnknownResult) || errors.Is(err, model.ErrVersionChanged) ||
		errors.Is(err, model.ErrIdentityChanged) || errors.Is(err, ErrNotFound) {
		// The action receipt is still durable. A stale or absent final
		// target must not promote it to full task completion.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &completion, nil
}

// ResolveLocalAIRetirementReceipts closes admitted recovery requests using only
// original durable postconditions. It never re-enters an executor, admits work,
// or opens a cloud connection. The removal audit still checks all references.
func (s *Store) ResolveLocalAIRetirementReceipts(ctx context.Context, now time.Time) error {
	var pending []model.AIRecoveryRequest
	if err := s.view(ctx, func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		present, err := aiInventoryTx(tx)
		if err != nil || !present {
			return errors.Join(ErrIntegrity, err)
		}
		return tx.Bucket([]byte("ai_recovery_receipts")).ForEach(func(key, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var record aiRecoveryRecord
			if json.Unmarshal(raw, &record) != nil || record.Request.ActionID != string(key) || record.Result.ActionID != string(key) {
				return ErrIntegrity
			}
			if record.Completed == nil {
				pending = append(pending, record.Request)
			}
			return nil
		})
	}); err != nil {
		return err
	}

	var unresolved error
	for _, request := range pending {
		if err := ctx.Err(); err != nil {
			return errors.Join(unresolved, err)
		}
		var err error
		switch {
		case request.Expected.Target.NamespaceID != "":
			_, err = s.ResolveAINamespaceRecovery(ctx, request.ActionID, now)
		case request.Action.DescriptorID == "refresh_directory":
			_, err = s.ResolveAIDirectoryRecovery(ctx, request.ActionID)
		case aiJobRecoveryDescriptor(request.Action.DescriptorID):
			err = s.resolveArchivedAIJobPostcondition(ctx, request)
		default:
			err = model.ErrUnknownResult
		}
		unresolved = errors.Join(unresolved, err)
	}
	return unresolved
}

func (s *Store) resolveArchivedAIJobPostcondition(ctx context.Context, request model.AIRecoveryRequest) error {
	if request.ActionHash != request.Digest() || !canonicalUUID(request.ActionID) ||
		request.Action.DescriptorVersion != 1 || request.Action.Arguments.EntryID != request.Expected.Target.EntryID ||
		request.Action.Arguments.Remote != "" || request.Action.Arguments.OperationID != "" {
		return model.ErrVersionChanged
	}
	// Rehash the independently confirmed snapshot's bytes before reopening a
	// writer transaction. The CAS below retains the same original job evidence.
	snapshot, err := s.VerifiedAIJobSnapshot(ctx, request.Expected)
	if err != nil {
		return err
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		var record aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", request.ActionID, &record); err != nil {
			return err
		}
		if record.Request != request || record.Result.ActionID != request.ActionID {
			return model.ErrVersionChanged
		}
		if record.Completed != nil {
			return nil
		}
		if record.Result.Outcome != "pending" && record.Result.Outcome != "unknown" {
			return model.ErrUnknownResult
		}
		current, completedAt, err := retiredVerifiedAIJobTx(tx, record)
		if err != nil {
			return err
		}
		if hashAIFailure(current) != hashAIFailure(snapshot) {
			return model.ErrVersionChanged
		}
		completed := model.AICompletedRecovery{ActionID: request.ActionID, DescriptorID: request.Action.DescriptorID,
			DescriptorVersion: request.Action.DescriptorVersion, Expected: request.Expected,
			BeforeEvidenceHash: request.Expected.InputHash, AfterEvidenceHash: hashAIFailure(snapshot),
			Outcome: "completed", CompletedAt: completedAt}
		completed.VerificationHash = hashAIFailure([]any{request.ActionHash, completed.BeforeEvidenceHash, completed.AfterEvidenceHash})
		record.Completed = &completed
		record.Result = model.AIActionResult{ActionID: request.ActionID, Outcome: "completed", EvidenceRefs: []string{completed.VerificationHash}}
		return put(tx, "ai_recovery_receipts", request.ActionID, record)
	})
}

func retiredVerifiedAIJobTx(tx *bolt.Tx, record aiRecoveryRecord) (model.Snapshot, time.Time, error) {
	if record.StartedAt.IsZero() || record.JobBinding == "" {
		return model.Snapshot{}, time.Time{}, model.ErrUnknownResult
	}
	entry, job, err := aiRecoveryJobIdentityTx(tx, record.Request.Expected)
	if err != nil {
		return model.Snapshot{}, time.Time{}, err
	}
	if !job.CompletedAt.After(record.StartedAt) {
		return model.Snapshot{}, time.Time{}, model.ErrUnknownResult
	}
	snapshot, err := confirmedResolutionSnapshotTx(tx, entry, job)
	return snapshot, job.CompletedAt, err
}
