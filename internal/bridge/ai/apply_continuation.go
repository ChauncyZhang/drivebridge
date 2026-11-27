package ai

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

// ApplyReceiptPort observes acceptance independently of final repair F3. It
// must never call Apply again to discover whether the original was accepted.
type ApplyReceiptPort interface {
	ReceiptAI(context.Context, model.MountID, string) (model.AIApplyReceipt, error)
}

func applyReceiptMatches(a model.AIApplyRequest, r model.AIApplyReceipt) bool {
	input, inputErr := hex.DecodeString(a.Expected.InputHash)
	b, err := hex.DecodeString(a.CandidateHash)
	return inputErr == nil && len(input) == 32 && hex.EncodeToString(input) == a.Expected.InputHash && err == nil && len(b) == 32 && hex.EncodeToString(b) == a.CandidateHash && uuid.Validate(a.RequestID) == nil && uuid.Validate(a.ValidationID) == nil && uuid.Validate(string(r.JobID)) == nil && r.RequestID == a.RequestID && r.ValidationID == a.ValidationID && r.CandidateHash == a.CandidateHash && r.EntryID == a.Expected.Target.EntryID && a.Expected.Generation != ^uint64(0) && r.Generation == a.Expected.Generation+1 && !r.AcceptedAt.IsZero() && (r.Origin == "ai" || r.Origin == "ai_undo")
}

func acceptedApplyExpected(t Task) (expected model.AIExpected, ok bool) {
	a, r := t.Apply, t.Receipt
	if a == nil || r == nil || !applyReceiptMatches(*a, *r) || a.Expected.IdentityDigest == "" || a.Expected.Target.NamespaceID != "" || a.Expected.Target.Type == "namespace_op" || a.Expected.Target.MountID != t.Target.MountID || a.Expected.Target.ProfileID != t.Target.ProfileID || a.Expected.Target.EntryID != t.Target.EntryID || a.Expected.Target.Type != t.Target.Type || t.Target.JobID != "" && a.Expected.Target.JobID != t.Target.JobID {
		return expected, false
	}
	expected = a.Expected
	expected.Target.JobID, expected.Target.ConflictID = r.JobID, ""
	if expected.Target.DiagnosticCycle == "" {
		expected.Target.DiagnosticCycle = string(a.Expected.Target.JobID)
	}
	expected.Generation = r.Generation
	return expected, true
}

func acceptedApplyContinuation(t Task) bool {
	expected, ok := acceptedApplyExpected(t)
	return ok && t.Recovery != nil && t.Capture != nil && t.Capture.Expected == t.Recovery.Expected && t.Recovery.Expected.Target == expected.Target && t.Recovery.Expected.Generation == expected.Generation && t.Recovery.Expected.IdentityDigest == expected.IdentityDigest
}

func (p *Pipeline) recheckAcceptedApply(ctx context.Context, t Task, s config.AISettings) (Task, bool, error) {
	receipts, ok := p.Worker.(ApplyReceiptPort)
	progressPort, hasProgress := p.Worker.(RecoveryProgressPort)
	if !ok || !hasProgress || t.Apply == nil || t.Recovery != nil {
		return t, false, nil
	}
	receipt, err := receipts.ReceiptAI(ctx, t.Target.MountID, t.Apply.RequestID)
	if err != nil || !applyReceiptMatches(*t.Apply, receipt) || t.Receipt != nil && *t.Receipt != receipt {
		t.NextAt, t.LastError = time.Now().Add(10*time.Second), "accepted_repair_receipt_pending"
		return t, true, nil
	}
	t.Receipt = &receipt
	expected, bound := acceptedApplyExpected(t)
	if !bound {
		return t, false, nil
	}
	progress, err := progressPort.AIRecoveryProgress(ctx, expected)
	if err != nil {
		t.NextAt, t.LastError = time.Now().Add(10*time.Second), "accepted_repair_progress_pending"
		return t, true, nil
	}
	if time.Now().Before(progress.RetryAt) {
		t.NextAt, t.LastError = progress.RetryAt, "original_recovery_cooldown"
		return t, true, nil
	}
	if progress.Stale {
		t.State, t.LastError = "stale", "input_changed"
		return t, true, nil
	}
	if progress.Done {
		t.State, t.LastError = "verifying", "original_repair_f3_pending"
		return t, true, nil
	}
	c := progress.Capture
	if c == nil || c.Expected.Target != expected.Target || c.Expected.Generation != expected.Generation || c.Expected.IdentityDigest != expected.IdentityDigest || c.Expected.PolicyRevision != s.PolicyRevision || t.Capture == nil || c.Kind != t.Capture.Kind || progress.PlanKind != "recover" || progress.NextAction == "" {
		t.NextAt, t.LastError = time.Now().Add(10*time.Second), "accepted_repair_revalidation_pending"
		return t, true, nil
	}
	b, err := hex.DecodeString(c.Expected.InputHash)
	if err != nil || len(b) != 32 {
		return t, false, nil
	}
	known := false
	for _, descriptor := range ScopedRecoveryDescriptors(c.Kind, RecoveryDescriptors(false)) {
		known = known || descriptor.ID == progress.NextAction
	}
	if !known {
		return t, false, nil
	}
	t.LastError = "accepted_repair_reauthorized"
	next, err := p.advanceOriginalRecovery(t, progress)
	return next, true, err
}

// Returning to the original apply observation preserves repair learning and
// its original receipt, instead of reporting recovery admission as the repair.
func (p *Pipeline) finishApplyContinuation(ctx context.Context, t Task, proof model.AICompletedRecovery) (Task, error) {
	if err := p.archiveRecovery(ctx, &t, *t.Recovery, "completed"); err != nil {
		return t, err
	}
	t.RecoveryHistory = append(t.RecoveryHistory, proof)
	t.Recovery, t.CompletedRecovery = nil, nil
	t.State, t.LastError = "verifying", "original_repair_f3_pending"
	return t, nil
}
