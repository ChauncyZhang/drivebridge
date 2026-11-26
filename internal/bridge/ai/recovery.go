package ai

import "github.com/rclone/rclone/internal/bridge/model"

func RecoveryHash(r model.AIRecoveryRequest) string {
	return hashJSON(struct {
		FailureCause string
		RecipeID     string
		Expected     model.AIExpected
		Action       model.AIRecoveryAction
	}{r.FailureCause, r.RecipeID, r.Expected, r.Action})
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
