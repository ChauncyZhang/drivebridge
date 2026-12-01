package store

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// AICreationObservation binds a read to the admitted original creation. It is
// issued before the read and can only commit against the same operation.
// Its acceptance records a candidate, never resource ownership or job success.
type AICreationObservation struct {
	owner   *Store
	request model.AIRecoveryRequest
	op      model.CreateOp
}

func creationObservationTx(tx *bolt.Tx, id string) (r aiRecoveryRecord, op model.CreateOp, err error) {
	if err = get(tx, "ai_recovery_receipts", id, &r); err != nil {
		return
	}
	if r.Request.ActionID != id || r.Result.ActionID != id || r.Request.Action.DescriptorID != "observe_pending_operation" || r.Completed != nil || r.StartedAt.IsZero() || r.JobBinding == "" || r.Result.Outcome != "pending" && r.Result.Outcome != "unknown" || tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+id)) != nil {
		return r, op, model.ErrUnknownResult
	}
	binding, err := aiJobRecoveryBindingTx(tx, r.Request)
	if err != nil {
		return r, op, err
	}
	if binding != r.JobBinding {
		return r, op, model.ErrVersionChanged
	}
	en, j, err := aiRecoveryJobIdentityTx(tx, r.Request.Expected)
	if err != nil {
		return r, op, err
	}
	op, err = createForJobTx(tx, j.Job.ID)
	if err != nil {
		return r, op, err
	}
	if !pendingCreate(op) || op.NeedsAttention || businessPause(op.PausedReason) || op.JobID != j.Job.ID || op.EntryID != en.ID || op.Generation != en.Generation || op.Kind != en.Kind || op.Input != j.Job.Local || op.Bundle != j.Job.Bundle || op.ParentToken == "" || op.TemporaryName == "" || op.Kind != model.KindFile && op.Kind != model.KindDocx {
		return r, op, model.ErrVersionChanged
	}
	return
}

func (s *Store) PrepareAICreationObservation(ctx context.Context, id string, op model.CreateOp) (out AICreationObservation, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		r, original, err := creationObservationTx(tx, id)
		if err != nil {
			return err
		}
		if hashAIFailure(original) != hashAIFailure(op) {
			return model.ErrVersionChanged
		}
		out = AICreationObservation{owner: s, request: r.Request, op: original}
		return nil
	})
	if err == nil {
		err = s.verifyResolutionBlob(ctx, op.Input)
	}
	if err != nil {
		out = AICreationObservation{}
	}
	return
}

// FinishAICreationObservation is called only after the read-only observer has
// independently verified the complete parent listing and captured contents.
// The candidate and original observation receipt share this single commit.
func (s *Store) FinishAICreationObservation(ctx context.Context, observed AICreationObservation, token, revision, contentHash, namespaceHash string) error {
	validHash := func(s string) bool {
		b, err := hex.DecodeString(s)
		return err == nil && len(b) == 32 && hex.EncodeToString(b) == s
	}
	if observed.owner != s || token == "" || !validHash(contentHash) || !validHash(namespaceHash) || observed.op.Kind == model.KindFile && contentHash != string(observed.op.Input) || observed.op.Kind == model.KindDocx && revision == "" {
		return ErrIntegrity
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, op, err := creationObservationTx(tx, observed.request.ActionID)
		if err != nil {
			return err
		}
		if r.Request != observed.request || hashAIFailure(op) != hashAIFailure(observed.op) {
			return model.ErrVersionChanged
		}
		if err = recordCreationObservedTx(tx, op.ID, token, revision); err != nil {
			return err
		}
		proof := model.AICompletedRecovery{ActionID: r.Request.ActionID, DescriptorID: r.Request.Action.DescriptorID, DescriptorVersion: r.Request.Action.DescriptorVersion, Expected: r.Request.Expected, BeforeEvidenceHash: r.Request.Expected.InputHash, AfterEvidenceHash: hashAIFailure([]any{op, token, revision, contentHash, namespaceHash}), Outcome: "completed", CompletedAt: time.Now().UTC()}
		proof.VerificationHash = hashAIFailure([]any{r.Request.ActionHash, proof.BeforeEvidenceHash, proof.AfterEvidenceHash})
		r.Completed = &proof
		r.Result = model.AIActionResult{ActionID: proof.ActionID, Outcome: "completed", EvidenceRefs: []string{proof.VerificationHash}}
		return put(tx, "ai_recovery_receipts", proof.ActionID, r)
	})
}
