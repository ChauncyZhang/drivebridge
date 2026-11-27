package ai

import "github.com/rclone/rclone/internal/bridge/model"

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
