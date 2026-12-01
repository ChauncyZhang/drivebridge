package store

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// AINamespaceObservation is an original-journal read capability. The engine may
// list ParentToken and confirm only the exact Entry token/kind and Name. It
// carries no authority to create, rename, move or delete a cloud object.
type AINamespaceObservation struct {
	Entry       model.Entry
	ParentToken string
	Name        string
	owner       *Store
	request     model.AIRecoveryRequest
	binding     string
	work        NamespaceWork
	destination NamespaceDestinationProof
}

func aiNamespaceInputHash(expected model.AIExpected, work NamespaceWork) string {
	failure := model.OnlineFailure{Cause: "unclassified_error", Outcome: "not_dispatched"}
	if work.Online != nil && work.Online.Last != nil {
		failure = *work.Online.Last
	}
	if work.Dispatched {
		failure.Outcome = "dispatched_unconfirmed"
	}
	expected.InputHash = ""
	return hashAIFailure([]any{expected, work, failure.ID, failure.Cause, failure.Outcome})
}

func aiNamespaceObservationTx(tx *bolt.Tx, req model.AIRecoveryRequest) (out AINamespaceObservation, err error) {
	r := req.Expected
	if req.ActionHash != req.Digest() || req.Action.DescriptorID != "observe_pending_operation" || req.Action.DescriptorVersion != 1 || r.Target.NamespaceID == "" || r.Target.JobID != "" || r.Target.ConflictID != "" || r.Target.RepositoryID != "" || r.Target.Type != "" && r.Target.Type != "namespace_op" || r.Target.EntryID == "" || req.Action.Arguments.EntryID != r.Target.EntryID || req.Action.Arguments.Remote != "" || req.Action.Arguments.OperationID != "" || req.Action.Arguments.DiagnosticCycle != "" && req.Action.Arguments.DiagnosticCycle != r.Target.DiagnosticCycle {
		return out, model.ErrUnsupportedContent
	}
	if len(r.InputHash) != 64 {
		return out, ErrIntegrity
	}
	if _, err = hex.DecodeString(r.InputHash); err != nil {
		return out, ErrIntegrity
	}
	var scope Scope
	if err = get(tx, "meta", "scope", &scope); err != nil {
		return
	}
	if r.Target.MountID != scope.MountID || r.Target.ProfileID != "" && r.Target.ProfileID != scope.ProfileID {
		return out, model.ErrIdentityChanged
	}
	var ns namespaceRecord
	if err = get(tx, "namespace", r.Target.NamespaceID, &ns); err != nil {
		return
	}
	if ns.Op.ID != r.Target.NamespaceID || ns.Op.Kind != "mkdir" || ns.Op.State != "finished" || ns.LocalReceipt || ns.LocalCancel || ns.FuseSoftRemove || ns.SafeSaveBackup || !ns.CompletedSteps["create_folder"] || namespaceWritePaused(ns.Op.Online) {
		return out, model.ErrUnsupportedContent
	}
	out.Entry, err = namespaceAIEntryTx(tx, scope, ns, r.Target.EntryID)
	if err != nil {
		return
	}
	if out.Entry.Token == "" || out.Entry.FrozenBy != "" || hashAIFailure([]any{scope, out.Entry.ID, out.Entry.Token, out.Entry.Kind}) != r.IdentityDigest {
		return out, model.ErrIdentityChanged
	}
	if out.Entry.Generation != r.Generation {
		return out, model.ErrGenerationChanged
	}
	cycle := ns.Op.ID
	if ns.Op.Online != nil && ns.Op.Online.CycleID != "" {
		cycle = ns.Op.Online.CycleID
	}
	if r.Target.DiagnosticCycle != cycle {
		return out, model.ErrVersionChanged
	}
	out.request, out.work = req, namespaceWork(ns)
	out.destination, err = namespaceDestinationTx(tx, ns.Op.ID)
	if err != nil {
		return out, err
	}
	out.Name, out.ParentToken = out.destination.Name, out.destination.ParentToken
	out.binding = hashAIFailure([]any{"drivebridge/namespace-observation/v1", scope, aiNamespaceFailureBinding(scope, ns), ns.Op.ResultID, out.Entry.ID, out.Entry.Token, out.Entry.Kind, out.Entry.Generation, out.destination.Parent.ID, out.destination.Parent.Kind, out.ParentToken, out.Name})
	return
}

func aiNamespaceRecordTx(tx *bolt.Tx, id string) (record aiRecoveryRecord, proof AINamespaceObservation, err error) {
	if err = get(tx, "ai_recovery_receipts", id, &record); err != nil {
		return
	}
	if record.Request.ActionID != id || record.Result.ActionID != id || record.StartedAt.IsZero() || record.NamespaceBinding == "" || tx.Bucket([]byte("meta")).Get([]byte("ai_canceled:"+id)) != nil {
		return record, proof, model.ErrVersionChanged
	}
	proof, err = aiNamespaceObservationTx(tx, record.Request)
	if err == nil && proof.binding != record.NamespaceBinding {
		err = model.ErrVersionChanged
	}
	return
}

func (s *Store) PrepareAINamespaceObservation(ctx context.Context, id string, now time.Time) (out AINamespaceObservation, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		record, proof, er := aiNamespaceRecordTx(tx, id)
		if er != nil {
			return er
		}
		if record.Completed != nil || now.Before(record.Result.RetryAt) || proof.work.Online != nil && now.Before(proof.work.Online.NotBefore) || !proof.work.ActionPending || !proof.work.Dispatched || proof.work.Step != "rename" {
			return model.ErrUnknownResult
		}
		proof.owner = s
		out = proof
		return nil
	})
	return
}

func finishAINamespaceReceiptTx(tx *bolt.Tx, record aiRecoveryRecord, work NamespaceWork, now time.Time) (out model.AICompletedRecovery, err error) {
	if work.ActionPending || work.Dispatched || !work.Completed["create_folder"] || !work.Completed["rename"] || work.Online != nil && !work.Online.Resolved || work.Online == nil && !work.Completed["observed_destination"] {
		return out, fmt.Errorf("original namespace incomplete (pending=%t dispatched=%t create=%t rename=%t resolved=%t): %w", work.ActionPending, work.Dispatched, work.Completed["create_folder"], work.Completed["rename"], work.Online != nil && work.Online.Resolved, model.ErrUnknownResult)
	}
	r := record.Request
	out = model.AICompletedRecovery{ActionID: r.ActionID, DescriptorID: r.Action.DescriptorID, DescriptorVersion: 1, Expected: r.Expected, BeforeEvidenceHash: r.Expected.InputHash, AfterEvidenceHash: hashAIFailure(work), Outcome: "completed", CompletedAt: now}
	out.VerificationHash = hashAIFailure([]any{r.ActionHash, out.BeforeEvidenceHash, out.AfterEvidenceHash})
	record.Completed = &out
	record.Result = model.AIActionResult{ActionID: r.ActionID, Outcome: "completed", EvidenceRefs: []string{out.VerificationHash}}
	err = put(tx, "ai_recovery_receipts", r.ActionID, record)
	return
}

// ConfirmAINamespaceObservation atomically confirms the original dispatched
// rename, original action, and original AI receipt. A stale read cannot clear a
// cancellation, a new generation, or a concurrently changed journal.
func (s *Store) ConfirmAINamespaceObservation(ctx context.Context, observed AINamespaceObservation, now time.Time) (out model.AICompletedRecovery, err error) {
	if observed.owner != s {
		return out, ErrIntegrity
	}
	err = s.update(ctx, func(tx *bolt.Tx) error {
		record, current, er := aiNamespaceRecordTx(tx, observed.request.ActionID)
		if er != nil {
			return er
		}
		if record.Completed != nil {
			out = *record.Completed
			return nil
		}
		if current.binding != observed.binding || current.Entry != observed.Entry || current.ParentToken != observed.ParentToken || current.Name != observed.Name || hashAIFailure(current.work) != hashAIFailure(observed.work) || now.Before(record.Result.RetryAt) || current.work.Online != nil && now.Before(current.work.Online.NotBefore) {
			return model.ErrVersionChanged
		}
		var ns namespaceRecord
		if er = get(tx, "namespace", current.work.Op.ID, &ns); er != nil {
			return er
		}
		if !ns.ActionPending || !ns.Dispatched || ns.CloudStep != "rename" {
			return model.ErrUnknownResult
		}
		if er = confirmNamespaceDestinationTx(tx, observed.destination); er != nil {
			return fmt.Errorf("acknowledge original mkdir: %w", er)
		}
		var finished namespaceRecord
		if er = get(tx, "namespace", ns.Op.ID, &finished); er != nil {
			return er
		}
		out, er = finishAINamespaceReceiptTx(tx, record, namespaceWork(finished), now)
		return er
	})
	return
}

// ResolveAINamespaceRecovery reads only original executor completion facts;
// absence from an error list and a successful directory listing are not proof.
func (s *Store) ResolveAINamespaceRecovery(ctx context.Context, id string, now time.Time) (out model.AICompletedRecovery, err error) {
	err = s.update(ctx, func(tx *bolt.Tx) error {
		record, proof, er := aiNamespaceRecordTx(tx, id)
		if er != nil {
			return er
		}
		if record.Completed != nil {
			out = *record.Completed
			return nil
		}
		out, er = finishAINamespaceReceiptTx(tx, record, proof.work, now)
		return er
	})
	return
}

// AINamespaceRecoveryDone checks only the identified original operation. It
// creates no recovery intent, budget, confirmation, or replacement journal.
func (s *Store) AINamespaceRecoveryDone(ctx context.Context, expected model.AIExpected) (done bool, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		r := model.AIRecoveryRequest{Expected: expected, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: expected.Target.EntryID}}}
		r.ActionHash = r.Digest()
		proof, er := aiNamespaceObservationTx(tx, r)
		if er != nil {
			return er
		}
		w := proof.work
		done = !w.ActionPending && !w.Dispatched && w.Completed["create_folder"] && w.Completed["rename"] && (w.Online != nil && w.Online.Resolved || w.Online == nil && w.Completed["observed_destination"])
		return nil
	})
	return
}
