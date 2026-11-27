package store

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// AIObservedRecovery keeps a producer-bound original journal available to the
// codec verifier. Only the issuing Store can commit it, after checking the
// exact same journal and identity again. It never resumes the original job.
type AIObservedRecovery struct {
	Entry       model.Entry
	Journal     JobJournal
	owner       *Store
	request     model.AIRecoveryRequest
	journalHash string
}

func observedRecoveryTx(tx *bolt.Tx, id string) (record aiRecoveryRecord, en model.Entry, journal JobJournal, err error) {
	if err = get(tx, "ai_recovery_receipts", id, &record); err != nil {
		return
	}
	r := record.Request
	if r.ActionID != id || record.Result.ActionID != id || r.Action.DescriptorID != "observe_pending_operation" || record.StartedAt.IsZero() || record.JobBinding == "" || record.Completed != nil || record.Result.Outcome != "pending" && record.Result.Outcome != "unknown" {
		return record, en, journal, model.ErrUnknownResult
	}
	binding, err := aiJobRecoveryBindingTx(tx, r)
	if err != nil {
		return record, en, journal, err
	}
	if binding != record.JobBinding {
		return record, en, journal, model.ErrVersionChanged
	}
	en, j, err := aiRecoveryJobIdentityTx(tx, r.Expected)
	if err != nil {
		return record, en, journal, err
	}
	if en.Kind != model.KindDocx || len(j.Operations) == 0 {
		return record, en, journal, model.ErrUnknownResult
	}
	for i := range j.Operations {
		if _, ok := j.Results[i]; !ok {
			return record, en, journal, model.ErrUnknownResult
		}
	}
	return record, en, jobJournal(j), nil
}

func (s *Store) PrepareAIObservedRecovery(ctx context.Context, id string) (out AIObservedRecovery, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		r, en, j, err := observedRecoveryTx(tx, id)
		if err != nil {
			return err
		}
		out = AIObservedRecovery{Entry: en, Journal: j, owner: s, request: r.Request, journalHash: hashAIFailure(j)}
		return nil
	})
	return
}

// The engine must independently verify every original before/after snapshot
// and codec effect before calling this atomic metadata acceptance transaction.
func (s *Store) FinishAIObservedRecovery(ctx context.Context, observed AIObservedRecovery) (out model.AICompletedRecovery, err error) {
	if observed.owner != s || observed.journalHash == "" || hashAIFailure(observed.Journal) != observed.journalHash {
		return out, ErrIntegrity
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		r, en, j, err := observedRecoveryTx(tx, observed.request.ActionID)
		if err != nil {
			return err
		}
		if r.Request != observed.request || hashAIFailure(j) != observed.journalHash || hashAIFailure(en) != hashAIFailure(observed.Entry) {
			return model.ErrVersionChanged
		}
		out = model.AICompletedRecovery{ActionID: r.Request.ActionID, DescriptorID: r.Request.Action.DescriptorID, DescriptorVersion: r.Request.Action.DescriptorVersion, Expected: r.Request.Expected, BeforeEvidenceHash: r.Request.Expected.InputHash, AfterEvidenceHash: observed.journalHash, Outcome: "completed", CompletedAt: time.Now().UTC()}
		out.VerificationHash = hashAIFailure([]any{r.Request.ActionHash, out.BeforeEvidenceHash, out.AfterEvidenceHash})
		r.Completed = &out
		r.Result = model.AIActionResult{ActionID: out.ActionID, Outcome: "completed", EvidenceRefs: []string{out.VerificationHash}}
		return put(tx, "ai_recovery_receipts", out.ActionID, r)
	})
	return
}
