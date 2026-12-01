package store

import (
	"context"
	"encoding/hex"
	"io"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func aiReadDescriptor(id string) bool { return id == "refresh_document" || id == "refresh_metadata" }

// AIReadObservation can only be prepared by this Store. Its byte verification
// happens before entry/config admission locks; the accepting transaction still
// rechecks the immutable snapshot, scope and original owner binding.
type AIReadObservation struct {
	owner    *Store
	snapshot model.Snapshot
}

func (s *Store) PrepareAIReadObservation(ctx context.Context, id model.SnapshotID) (AIReadObservation, error) {
	snapshot, err := s.VerifiedSnapshot(ctx, id)
	return AIReadObservation{owner: s, snapshot: snapshot}, err
}

func aiReadBindingTx(tx *bolt.Tx, req model.AIRecoveryRequest) (binding string, en model.Entry, err error) {
	r := req.Expected
	if !aiReadDescriptor(req.Action.DescriptorID) || req.Action.DescriptorVersion != 1 || req.ActionHash != req.Digest() || len(r.InputHash) != 64 || r.Target.NamespaceID != "" || req.Action.Arguments.EntryID != r.Target.EntryID || req.Action.Arguments.Remote != "" || req.Action.Arguments.OperationID != "" {
		return binding, en, model.ErrUnsupportedContent
	}
	if _, err = hex.DecodeString(r.InputHash); err != nil {
		return binding, en, ErrIntegrity
	}
	var scope Scope
	if err = get(tx, "meta", "scope", &scope); err != nil {
		return
	}
	if scope.MountID != r.Target.MountID || r.Target.ProfileID != "" && scope.ProfileID != r.Target.ProfileID {
		return binding, en, model.ErrIdentityChanged
	}
	en, _, live, err := aiFailureEntryTx(tx, r.Target.EntryID)
	if err != nil {
		return binding, en, err
	}
	if !live || en.FrozenBy != "" || en.Generation != r.Generation || en.MountID != scope.MountID || en.Token == "" {
		return binding, en, model.ErrVersionChanged
	}
	if en.Kind != model.KindDocx && en.Kind != model.KindFile {
		return binding, en, model.ErrUnsupportedContent
	}
	if r.Target.JobID != "" {
		if _, _, err = aiRecoveryJobIdentityTx(tx, r); err != nil {
			return binding, en, err
		}
	} else {
		identity := scope.IdentityHash
		if en.Kind == model.KindFile && !model.IsMarkdownFile(en) {
			identity = hashAIFailure([]any{scope, en.ID, en.Token, en.Kind})
		}
		if identity == "" || identity != r.IdentityDigest {
			return binding, en, model.ErrIdentityChanged
		}
	}
	return hashAIFailure([]any{scope, en.ID, en.Token, en.Kind, en.Remote, en.Generation, en.Local}), en, nil
}

// completeAIReadTx is called only with a freshly verified capture, or in the
// transaction that first saves the actual whole-file observation. The proof
// and original snapshot association become durable together, before a reply.
func completeAIReadTx(tx *bolt.Tx, record *aiRecoveryRecord, snapshot model.Snapshot) error {
	if record.StartedAt.IsZero() || record.ReadBinding == "" {
		return model.ErrUnknownResult
	}
	binding, en, err := aiReadBindingTx(tx, record.Request)
	if err != nil {
		return err
	}
	if binding != record.ReadBinding || snapshot.Token != en.Token || snapshot.ContentBlob() == "" {
		return model.ErrVersionChanged
	}
	if en.Kind == model.KindDocx && snapshot.XML == "" || en.Kind == model.KindFile && snapshot.FileData == "" {
		return model.ErrUnsupportedContent
	}
	if en.Kind == model.KindDocx || model.IsMarkdownFile(en) {
		if snapshot.ConflictVersion() != record.Request.Expected.RemoteRevision || snapshot.Bundle != record.Request.Expected.Bundle && en.Kind == model.KindDocx {
			return model.ErrVersionChanged
		}
	}
	var stored snapshotRecord
	if err = get(tx, "snapshots", string(snapshot.ID), &stored); err != nil {
		return err
	}
	if hashAIFailure(stored.Snapshot) != hashAIFailure(snapshot) {
		return ErrIntegrity
	}
	request := record.Request
	proof := model.AICompletedRecovery{ActionID: request.ActionID, DescriptorID: request.Action.DescriptorID, DescriptorVersion: request.Action.DescriptorVersion, Expected: request.Expected, BeforeEvidenceHash: request.Expected.InputHash, AfterEvidenceHash: hashAIFailure(snapshot), Outcome: "completed", CompletedAt: time.Now().UTC()}
	proof.VerificationHash = hashAIFailure([]any{request.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
	record.ObservationSnapshot, record.Completed = snapshot.ID, &proof
	record.Result = model.AIActionResult{ActionID: request.ActionID, Outcome: "completed", EvidenceRefs: []string{proof.VerificationHash}}
	if request.Expected.Target.JobID != "" {
		job := request.Expected.Target.JobID
		return put(tx, "recovery", string(job)+":"+string(snapshot.ID), recoveryRecord{JobID: job, SnapshotID: snapshot.ID})
	}
	return nil
}

// SaveAIRecoveryFileSnapshot validates the declared length before atomically
// saving the actual snapshot and its original readonly action receipt.
func (s *Store) SaveAIRecoveryFileSnapshot(ctx context.Context, id, token string, identity model.FileIdentity, src io.Reader, size int64) (sn model.Snapshot, err error) {
	sn, err = s.importFileSnapshot(ctx, token, identity, src)
	if err != nil {
		return
	}
	if sn.Size != size {
		return sn, ErrIntegrity
	}
	sn, err = s.prepareSnapshot(sn)
	if err != nil {
		return
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		var record aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &record); err != nil {
			return err
		}
		if record.Request.ActionID != id || record.Result.ActionID != id {
			return ErrIntegrity
		}
		if record.Completed != nil {
			return model.ErrVersionChanged
		}
		if err := s.saveSnapshot(tx, sn); err != nil {
			return err
		}
		if err := completeAIReadTx(tx, &record, sn); err != nil {
			return err
		}
		return put(tx, "ai_recovery_receipts", id, record)
	})
	return
}

// Only an admitted current readonly request may resume the same observation.
// This is not a mutation retry, and legacy rows lacking admission binding are
// deliberately ineligible until the versioned adoption protocol handles them.
func (s *Store) AIReadRecoveryPending(ctx context.Context, id string, now time.Time) (pending bool, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var record aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", id, &record); err != nil {
			return err
		}
		if record.Request.ActionID != id || record.Result.ActionID != id {
			return ErrIntegrity
		}
		if record.Completed != nil || record.StartedAt.IsZero() || record.ReadBinding == "" || now.Before(record.Result.RetryAt) || record.Result.Outcome != "pending" && record.Result.Outcome != "unknown" || tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+id)) != nil {
			return nil
		}
		binding, _, err := aiReadBindingTx(tx, record.Request)
		if err != nil {
			return err
		}
		if binding != record.ReadBinding {
			return model.ErrVersionChanged
		}
		if job := record.Request.Expected.Target.JobID; job != "" {
			j, err := jobTx(tx, job)
			if err != nil {
				return err
			}
			if j.Online != nil && now.Before(j.Online.NotBefore) {
				return nil
			}
		}
		pending = true
		return nil
	})
	return
}

// AIReadRecoveryRecheck binds a readonly recheck to the exact accepted intent
// and returns its persisted source deadline before any new source capture.
func (s *Store) AIReadRecoveryRecheck(ctx context.Context, req model.AIRecoveryRequest) (retryAt time.Time, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var r aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", req.ActionID, &r); err != nil {
			return err
		}
		if r.Request != req || r.Result.ActionID != req.ActionID || r.Completed != nil || r.StartedAt.IsZero() || r.ReadBinding == "" || r.Result.Outcome != "pending" && r.Result.Outcome != "unknown" || tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+req.ActionID)) != nil {
			return model.ErrUnknownResult
		}
		binding, _, err := aiReadBindingTx(tx, req)
		if err != nil {
			if en, er := entryTx(tx, req.Expected.Target.EntryID); er == nil && en.Generation != req.Expected.Generation {
				return model.ErrGenerationChanged
			}
			return err
		}
		if binding != r.ReadBinding {
			return model.ErrVersionChanged
		}
		retryAt = r.Result.RetryAt
		if req.Expected.Target.JobID != "" {
			j, err := jobTx(tx, req.Expected.Target.JobID)
			if err != nil {
				return err
			}
			if j.Online != nil && j.Online.NotBefore.After(retryAt) {
				retryAt = j.Online.NotBefore
			}
		}
		return nil
	})
	return
}

// A newly observed server deadline remains relevant when the read's input
// changed before execution. Preserve it on the exact current original intent
// without certifying that the read or its blocked job completed.
func (s *Store) DeferAIReadRecovery(ctx context.Context, req model.AIRecoveryRequest, until time.Time) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		var record aiRecoveryRecord
		if err := get(tx, "ai_recovery_receipts", req.ActionID, &record); err != nil {
			return err
		}
		if record.Completed != nil {
			return nil
		}
		if record.Request != req || record.Result.ActionID != req.ActionID || record.StartedAt.IsZero() || record.ReadBinding == "" {
			return model.ErrUnknownResult
		}
		binding, _, err := aiReadBindingTx(tx, req)
		if err != nil {
			return err
		}
		if binding != record.ReadBinding {
			return model.ErrVersionChanged
		}
		if until.After(record.Result.RetryAt) {
			record.Result.RetryAt = until
		}
		return put(tx, "ai_recovery_receipts", req.ActionID, record)
	})
}
