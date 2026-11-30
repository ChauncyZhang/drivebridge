package ai

import (
	"encoding/hex"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
)

// Explicit worker absence can re-enter only the same original-job admission.
// An unknown receipt cannot take this path; the worker still owns all fresh
// identity, current policy, cooldown and unresolved-operation checks.
func absentOriginalJobAdmission(t Task) bool {
	r := t.Recovery
	if r == nil || t.Capture == nil || r.Expected != t.Capture.Expected || uuid.Validate(r.ActionID) != nil || r.ActionHash != RecoveryHash(*r) || r.Action.DescriptorVersion != 1 || r.Expected.Target.JobID == "" || r.Expected.Target.NamespaceID != "" || r.Expected.Target.MountID != t.Target.MountID || r.Expected.Target.EntryID != t.Target.EntryID || r.Expected.Target.JobID != t.Target.JobID && !acceptedApplyContinuation(t) || r.Expected.IdentityDigest == "" || len(r.Expected.InputHash) != 64 || r.Action.Arguments.EntryID != r.Expected.Target.EntryID || r.Action.Arguments.Remote != "" || r.Action.Arguments.OperationID != "" || r.Action.Arguments.DiagnosticCycle != "" && r.Action.Arguments.DiagnosticCycle != r.Expected.Target.DiagnosticCycle {
		return false
	}
	if _, err := hex.DecodeString(r.Expected.InputHash); err != nil {
		return false
	}
	return r.Action.DescriptorID == "retry_not_dispatched" || r.Action.DescriptorID == "replan_latest" || r.Action.DescriptorID == "resume_dependency"
}

// Identify the exact namespace read contract. Callers separately require
// explicit delivery absence and current policy, or a matching completed
// original-journal receipt. This identity check authorizes no cloud operation.
func originalNamespaceObservationIntent(t Task) bool {
	r := t.Recovery
	target := t.ActionTarget()
	if r == nil || t.Capture == nil || r.Expected != t.Capture.Expected || uuid.Validate(r.ActionID) != nil || r.ActionHash != RecoveryHash(*r) || r.Action.DescriptorID != "observe_pending_operation" || r.Action.DescriptorVersion != 1 || r.Expected.Target.NamespaceID == "" || r.Expected.Target.NamespaceID != target.NamespaceID || r.Expected.Target.MountID != target.MountID || target.EntryID != "" && r.Expected.Target.EntryID != target.EntryID || r.Expected.IdentityDigest == "" || r.Expected.Generation == 0 || len(r.Expected.InputHash) != 64 || r.FailureCause != t.Capture.Failure.Cause || r.Action.Arguments.EntryID != r.Expected.Target.EntryID || r.Action.Arguments.Remote != "" || r.Action.Arguments.OperationID != "" || r.Action.Arguments.DiagnosticCycle != "" && r.Action.Arguments.DiagnosticCycle != r.Expected.Target.DiagnosticCycle {
		return false
	}
	if _, err := hex.DecodeString(r.Expected.InputHash); err != nil {
		return false
	}
	actions := AdmissibleRecoveryDescriptors(*t.Capture, RecoveryDescriptors(false))
	return len(actions) == 1 && actions[0].ID == "observe_pending_operation" && actions[0].ReadOnly
}

func RecoveryHash(r model.AIRecoveryRequest) string {
	return r.Digest()
}

// The worker owns the observation; the runner still binds its receipt to the
// exact persisted request before treating it as evidence or learning from it.
func RecoveryReceiptMatches(r model.AIRecoveryRequest, p model.AICompletedRecovery) bool {
	if r.ActionID == "" || r.ActionHash != RecoveryHash(r) || p.ActionID != r.ActionID || p.DescriptorID != r.Action.DescriptorID || p.DescriptorVersion != r.Action.DescriptorVersion || p.Expected != r.Expected || p.Outcome != "completed" || p.CompletedAt.IsZero() || p.BeforeEvidenceHash == "" || p.BeforeEvidenceHash != r.Expected.InputHash || p.AfterEvidenceHash == "" {
		return false
	}
	known := false
	for _, d := range RecoveryDescriptors(true) {
		known = known || d.ID == p.DescriptorID && d.Version == p.DescriptorVersion
	}
	return known && p.VerificationHash == hashJSON([]any{r.ActionHash, p.BeforeEvidenceHash, p.AfterEvidenceHash})
}

func RecoveryDescriptors(directory bool) []ActionDescriptor {
	out := []ActionDescriptor{
		{"refresh_metadata", 1, true, "Read authoritative document/file metadata through a complete observation; no upload."},
		{"refresh_document", 1, true, "Read a fresh document/file snapshot and verify its stored content; no upload."},
		{"observe_pending_operation", 1, true, "Read back unresolved original operations and verify their effects without planning or dispatching any new writes."},
		{"retry_not_dispatched", 1, false, "Admit the existing job only if its durable journal proves no unconfirmed operation; respects upstream cooldown."},
		{"replan_latest", 1, false, "Replan the same existing job after fresh observation, only with no unconfirmed dispatch."},
		{"resume_dependency", 1, false, "Resume a blocked dependency through existing admission; never bypass unresolved operations."},
	}
	if directory {
		out = append(out, ActionDescriptor{"refresh_directory", 1, true, "Refresh existing mount directory metadata through its read-only refresh capability."})
	}
	return out
}

func ScopedRecoveryDescriptors(kind model.Kind, all []ActionDescriptor) []ActionDescriptor {
	if kind != model.KindFolder {
		return all
	}
	out := []ActionDescriptor{}
	for _, d := range all {
		if d.ID == "refresh_directory" {
			out = append(out, d)
		}
	}
	return out
}
