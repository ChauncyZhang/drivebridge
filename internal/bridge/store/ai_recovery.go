package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type aiRecoveryRecord struct {
	StartedAt                 time.Time
	BeforeDirectoryVerifiedAt time.Time
	ReadBinding               string
	JobBinding                string
	NamespaceBinding          string
	ObservationSnapshot       model.SnapshotID
	Request                   model.AIRecoveryRequest
	Result                    model.AIActionResult
	Completed                 *model.AICompletedRecovery
}

// BeginAIRecovery is an immutable intent, committed before any action executes.
func (s *Store) BeginAIRecovery(ctx context.Context, req model.AIRecoveryRequest, observation ...AIReadObservation) (result model.AIActionResult, started bool, err error) {
	if uuid.Validate(req.ActionID) != nil || len(req.ActionHash) != 64 || len(observation) > 1 {
		return result, false, ErrIntegrity
	}
	var observed model.Snapshot
	if len(observation) == 1 {
		if observation[0].owner != s || observation[0].snapshot.ID == "" {
			return result, false, ErrIntegrity
		}
		observed = observation[0].snapshot
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		if tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+req.ActionID)) != nil {
			return model.ErrVersionChanged
		}
		if req.RecipeID != "" {
			var rule model.AIRuleRecord
			if er := get(tx, "ai_rules", req.RecipeID, &rule); er != nil {
				return er
			}
			if rule.Quarantined {
				return model.ErrVersionChanged
			}
		}
		b := tx.Bucket([]byte("ai_recovery_receipts"))
		var old aiRecoveryRecord
		if raw := b.Get([]byte(req.ActionID)); raw != nil {
			if json.Unmarshal(raw, &old) != nil {
				return ErrIntegrity
			}
			if old.Request.ActionID != req.ActionID || old.Result.ActionID != req.ActionID {
				return ErrIntegrity
			}
			if old.Request.ActionHash != req.ActionHash {
				return model.ErrVersionChanged
			}
			if observed.ID != "" && old.Completed == nil {
				if err := completeAIReadTx(tx, &old, observed); err != nil {
					return err
				}
				if err := put(tx, "ai_recovery_receipts", req.ActionID, old); err != nil {
					return err
				}
			}
			result = old.Result
			return nil
		}
		args := req.Action.Arguments
		args.DiagnosticCycle = req.Expected.Target.DiagnosticCycle
		raw, _ := json.Marshal([]any{req.Expected.InputHash, req.Expected.Target, req.Action.DescriptorID, req.Action.DescriptorVersion, args})
		sum := sha256.Sum256(raw)
		key := []byte("ai_action_input:" + hex.EncodeToString(sum[:]))
		if previous := tx.Bucket([]byte("meta")).Get(key); previous != nil && string(previous) != req.ActionID {
			return model.ErrAIRepeatedAction
		}
		if err := tx.Bucket([]byte("meta")).Put(key, []byte(req.ActionID)); err != nil {
			return err
		}
		result = model.AIActionResult{ActionID: req.ActionID, Outcome: "pending"}
		var before Metadata
		if req.Action.DescriptorID == "refresh_directory" {
			if err := get(tx, "metadata", string(req.Expected.Target.EntryID), &before); err != nil {
				return err
			}
		}
		record := aiRecoveryRecord{Request: req, Result: result, StartedAt: time.Now().UTC(), BeforeDirectoryVerifiedAt: before.DirectoryVerifiedAt}
		if aiReadDescriptor(req.Action.DescriptorID) {
			record.ReadBinding, _, err = aiReadBindingTx(tx, req)
			if err != nil {
				return err
			}
		}
		if req.Expected.Target.NamespaceID != "" {
			var proof AINamespaceObservation
			proof, err = aiPendingNamespaceRecoveryTx(tx, req)
			if err != nil {
				return err
			}
			record.NamespaceBinding = proof.binding
		} else if aiJobRecoveryDescriptor(req.Action.DescriptorID) {
			record.JobBinding, err = aiJobRecoveryBindingTx(tx, req)
			if err != nil {
				return err
			}
		}
		if observed.ID != "" {
			if err := completeAIReadTx(tx, &record, observed); err != nil {
				return err
			}
		}
		started, result = true, record.Result
		return put(tx, "ai_recovery_receipts", req.ActionID, record)
	})
	return
}

// RetireUnacceptedAIRecovery confirms absence and prevents later admission in
// the same Store transaction. An existing receipt may still own an effect.
func (s *Store) RetireUnacceptedAIRecovery(ctx context.Context, req model.AIRecoveryRequest) (proof model.AIUnacceptedRecovery, err error) {
	target, action := req.Expected.Target, req.Action
	args := action.Arguments
	input, err := hex.DecodeString(req.Expected.InputHash)
	if !canonicalUUID(req.ActionID) || req.ActionHash != req.Digest() || err != nil || len(input) != sha256.Size ||
		req.Expected.IdentityDigest == "" || action.DescriptorVersion != 1 || args.EntryID != target.EntryID ||
		args.Remote != "" || args.OperationID != "" || args.DiagnosticCycle != "" && args.DiagnosticCycle != target.DiagnosticCycle {
		return proof, ErrIntegrity
	}
	if s.protection == nil {
		return proof, ErrHistoryProtectionRequired
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		if target.MountID != s.scope.MountID || target.ProfileID != "" && target.ProfileID != s.scope.ProfileID {
			return model.ErrIdentityChanged
		}
		if present, err := aiInventoryTx(tx); err != nil || !present {
			return errors.Join(ErrIntegrity, err)
		}
		var existing aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", req.ActionID, &existing); !errors.Is(err, ErrNotFound) {
			if err != nil {
				return err
			}
			if existing.Request != req || existing.Result.ActionID != req.ActionID {
				return model.ErrVersionChanged
			}
			return model.ErrUnknownResult
		}
		if tx.Bucket([]byte("ai_receipts")).Get([]byte(req.ActionID)) != nil {
			return model.ErrVersionChanged
		}
		if err := s.verifyUnacceptedRecoveryTargetTx(tx, req); err != nil {
			return err
		}
		meta := tx.Bucket([]byte("meta"))
		source := string(meta.Get([]byte("history_source")))
		if !canonicalUUID(source) {
			return ErrIntegrity
		}
		if err := meta.Put([]byte("ai_canceled:"+req.ActionID), []byte("1")); err != nil {
			return err
		}
		proof = model.AIUnacceptedRecovery{Recovery: req, StoreSource: source}
		return nil
	})
	return
}

func (s *Store) verifyUnacceptedRecoveryTargetTx(tx *bolt.Tx, req model.AIRecoveryRequest) error {
	id, target := req.Action.DescriptorID, req.Expected.Target
	switch {
	case target.NamespaceID != "":
		if id != "observe_pending_operation" {
			return model.ErrUnsupportedContent
		}
		_, err := aiPendingNamespaceRecoveryTx(tx, req)
		return err
	case aiReadDescriptor(id):
		_, _, err := aiReadBindingTx(tx, req)
		return err
	case aiJobRecoveryDescriptor(id):
		_, err := aiJobRecoveryBindingTx(tx, req)
		return err
	case id == "refresh_directory":
		en, metadata, err := aiDirectoryRecoveryTargetTx(tx, s.scope, req.Expected)
		if err != nil {
			return err
		}
		cycle := string(en.ID)
		if metadata.DirectoryOnline != nil {
			cycle = metadata.DirectoryOnline.CycleID
		}
		if cycle == "" || cycle != target.DiagnosticCycle {
			return model.ErrVersionChanged
		}
		return nil
	default:
		return model.ErrUnsupportedContent
	}
}

func aiPendingNamespaceRecoveryTx(tx *bolt.Tx, req model.AIRecoveryRequest) (proof AINamespaceObservation, err error) {
	proof, err = aiNamespaceObservationTx(tx, req)
	if err != nil {
		return proof, err
	}
	if !proof.work.ActionPending || !proof.work.Dispatched || proof.work.Step != "rename" {
		return proof, model.ErrUnknownResult
	}
	if aiNamespaceInputHash(req.Expected, proof.work) != req.Expected.InputHash {
		return proof, model.ErrVersionChanged
	}
	return proof, nil
}

func aiDirectoryRecoveryTargetTx(tx *bolt.Tx, scope Scope, expected model.AIExpected) (en model.Entry, metadata Metadata, err error) {
	en, err = entryTx(tx, expected.Target.EntryID)
	if err != nil {
		return
	}
	if err = get(tx, "metadata", string(en.ID), &metadata); err != nil {
		return
	}
	if en.Kind != model.KindFolder || en.Generation != expected.Generation || en.FrozenBy != "" ||
		metadata.Tombstone || hashAIFailure([]any{scope, en.ID, en.Token, en.Remote}) != expected.IdentityDigest {
		err = model.ErrVersionChanged
	}
	return
}

// ResolveAIDirectoryRecovery verifies and stores the original postcondition in
// one transaction. It performs no cloud operation and never restarts an action.
// Legacy records without admission evidence conservatively remain unknown.
func (s *Store) ResolveAIDirectoryRecovery(ctx context.Context, id string) (out model.AICompletedRecovery, err error) {
	err = s.update(ctx, func(tx *bolt.Tx) error {
		var record aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &record); err != nil {
			return err
		}
		if record.Completed != nil {
			out = *record.Completed
			return nil
		}
		after, verifiedAt, err := aiDirectoryRecoveryEffectTx(tx, id, record)
		if err != nil {
			return err
		}
		r := record.Request
		out = model.AICompletedRecovery{ActionID: id, DescriptorID: r.Action.DescriptorID, DescriptorVersion: r.Action.DescriptorVersion, Expected: r.Expected, BeforeEvidenceHash: r.Expected.InputHash, AfterEvidenceHash: after, Outcome: "completed", CompletedAt: verifiedAt}
		out.VerificationHash = hashAIFailure([]any{r.ActionHash, out.BeforeEvidenceHash, out.AfterEvidenceHash})
		record.Completed = &out
		record.Result = model.AIActionResult{ActionID: id, Outcome: "completed", EvidenceRefs: []string{out.VerificationHash}}
		return put(tx, "ai_recovery_receipts", id, record)
	})
	return
}
func aiDirectoryRecoveryEffectTx(tx *bolt.Tx, id string, record aiRecoveryRecord) (string, time.Time, error) {
	r := record.Request
	if record.StartedAt.IsZero() || r.ActionID != id || r.ActionHash != r.Digest() || len(r.Expected.InputHash) != 64 || r.Action.DescriptorID != "refresh_directory" || r.Action.DescriptorVersion != 1 || r.Expected.Target.NamespaceID != "" || r.Action.Arguments.EntryID != r.Expected.Target.EntryID || r.Action.Arguments.Remote != "" || r.Action.Arguments.OperationID != "" {
		return "", time.Time{}, model.ErrUnknownResult
	}
	if _, err := hex.DecodeString(r.Expected.InputHash); err != nil {
		return "", time.Time{}, model.ErrUnknownResult
	}
	var scope Scope
	if err := get(tx, "meta", "scope", &scope); err != nil {
		return "", time.Time{}, err
	}
	if scope.MountID != r.Expected.Target.MountID || r.Expected.Target.ProfileID != "" && r.Expected.Target.ProfileID != scope.ProfileID {
		return "", time.Time{}, model.ErrIdentityChanged
	}
	en, metadata, err := aiDirectoryRecoveryTargetTx(tx, scope, r.Expected)
	if err != nil {
		return "", time.Time{}, err
	}
	if !metadata.DirectoryVerifiedAt.After(record.StartedAt) || !metadata.DirectoryVerifiedAt.After(record.BeforeDirectoryVerifiedAt) {
		return "", time.Time{}, model.ErrUnknownResult
	}
	if online := metadata.DirectoryOnline; online != nil {
		if !online.Resolved || online.CycleID == "" || online.CycleID != r.Expected.Target.DiagnosticCycle || online.Last != nil && !metadata.DirectoryVerifiedAt.After(online.Last.At) {
			return "", time.Time{}, model.ErrUnknownResult
		}
	} else if r.Expected.Target.DiagnosticCycle != string(en.ID) {
		return "", time.Time{}, model.ErrUnknownResult
	}
	after := hashAIFailure(struct {
		Entry      model.EntryID
		VerifiedAt time.Time
	}{en.ID, metadata.DirectoryVerifiedAt})
	return after, metadata.DirectoryVerifiedAt, nil
}

func (s *Store) FinishAIRecovery(ctx context.Context, id string, result model.AIActionResult, completed *model.AICompletedRecovery) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		var old aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &old); err != nil {
			return err
		}
		if old.Completed != nil {
			return nil
		}
		if result.ActionID != id || completed != nil && (completed.ActionID != id || result.Outcome != "completed") {
			return ErrIntegrity
		}
		old.Result = result
		old.Completed = completed
		return put(tx, "ai_recovery_receipts", id, old)
	})
}
func (s *Store) AIRecoveryReceipt(ctx context.Context, id string) (out model.AICompletedRecovery, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var old aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &old); err != nil {
			return err
		}
		if old.Completed == nil {
			return model.ErrUnknownResult
		}
		out = *old.Completed
		return nil
	})
	return
}

func (s *Store) AIRecoveryIntent(ctx context.Context, id string) (out model.AIRecoveryRequest, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var r aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &r); err != nil {
			return err
		}
		out = r.Request
		return nil
	})
	return
}

// ConfirmedAINamespaceReceipt reads only durable completion of this exact
// namespace request. A missing or unfinished record conveys no new authority.
func (s *Store) ConfirmedAINamespaceReceipt(ctx context.Context, request model.AIRecoveryRequest) (out model.AICompletedRecovery, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var record aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", request.ActionID, &record); err != nil {
			if err == ErrNotFound {
				return model.ErrAIReceiptAbsent
			}
			return err
		}
		if record.Request != request || record.NamespaceBinding == "" || record.Result.ActionID != request.ActionID {
			return model.ErrVersionChanged
		}
		if record.Completed == nil {
			return model.ErrUnknownResult
		}
		out = *record.Completed
		return nil
	})
	return
}
