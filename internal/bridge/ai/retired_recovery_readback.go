package ai

import (
	"context"

	"github.com/rclone/rclone/internal/bridge/model"
)

func (r *Repository) OriginalRetiredRecoveryReadback(ctx context.Context, id string, revision uint64, retained bool) (*OriginalRecoveryObservation, error) {
	_, observation, err := r.originalRecoveryReadback(ctx, id, revision, retained, true)
	return observation, err
}

func originalRetiredRecoveryIntent(t Task) bool {
	r, target := t.Recovery, t.ActionTarget()
	if r == nil || t.Capture == nil || r.Expected != t.Capture.Expected || r.ActionHash != r.Digest() ||
		!repositoryUUID(r.ActionID) || !repositoryHash(r.Expected.InputHash) || r.Expected.IdentityDigest == "" ||
		!taskTargetShapeMatches(t, r.Expected.Target) || r.Expected.Target.EntryID == "" ||
		r.Expected.Target.MountID != target.MountID || r.Expected.Target.EntryID != target.EntryID ||
		r.Expected.Target.NamespaceID != "" || target.NamespaceID != "" || r.Expected.Target.JobID != target.JobID ||
		r.Expected.Target.ConflictID != target.ConflictID ||
		target.DiagnosticCycle != "" && r.Expected.Target.DiagnosticCycle != target.DiagnosticCycle ||
		r.FailureCause != t.Capture.Failure.Cause || r.Action.DescriptorVersion != 1 ||
		r.Action.Arguments.EntryID != target.EntryID || r.Action.Arguments.Remote != "" || r.Action.Arguments.OperationID != "" ||
		r.Action.Arguments.DiagnosticCycle != "" && r.Action.Arguments.DiagnosticCycle != r.Expected.Target.DiagnosticCycle {
		return false
	}
	if target.JobID == "" {
		return t.Capture.Kind == model.KindFolder && r.Action.DescriptorID == "refresh_directory"
	}
	return (t.Capture.Kind == model.KindFile || t.Capture.Kind == model.KindDocx) && originalRetiredJobDescriptor(r.Action.DescriptorID)
}

func originalRetiredJobDescriptor(id string) bool {
	switch id {
	case "retry_not_dispatched", "replan_latest", "resume_dependency", "observe_pending_operation":
		return true
	}
	return false
}

// RetiredRecoveryCompletionMatches checks the shape of the final target
// evidence supplied by the authenticated original Store retirement.
func RetiredRecoveryCompletionMatches(req model.AIRecoveryRequest, completion model.AIRetiredRecoveryCompletion) bool {
	target := req.Expected.Target
	if target.NamespaceID != "" || !repositoryHash(completion.EvidenceHash) {
		return false
	}
	switch completion.Kind {
	case "directory":
		return req.Action.DescriptorID == "refresh_directory" && target.JobID == "" && completion.SnapshotID == ""
	case "job":
		return originalRetiredJobDescriptor(req.Action.DescriptorID) && target.JobID != "" && repositoryUUID(string(completion.SnapshotID))
	}
	return false
}

// ConfirmRetiredRecoveryReadback is passive. For a file job, the action proof
// can describe only an observed step, so the original final snapshot is also
// required. The task keeps both records and its original quota and identity.
func (r *Repository) ConfirmRetiredRecoveryReadback(ctx context.Context, observation OriginalRecoveryObservation, row model.AIRetiredRecovery) error {
	task, current, err := r.originalRecoveryReadback(ctx, observation.TaskID, observation.Revision, observation.RetainedSource, true)
	if err != nil {
		return err
	}
	if current == nil || *current != observation {
		return ErrTaskChanged
	}
	if row.Request != observation.Request || !RecoveryReceiptMatches(observation.Request, row.Proof) {
		return ErrEvidenceIntegrity
	}
	if !originalNamespaceObservationIntent(task) {
		if row.TargetCompletion == nil {
			return model.ErrUnknownResult
		}
		if !RetiredRecoveryCompletionMatches(observation.Request, *row.TargetCompletion) {
			return ErrEvidenceIntegrity
		}
		task.RecoveryCompletion = row.TargetCompletion
	}
	task.CompletedRecovery = &row.Proof
	return r.saveOriginalReadback(ctx, task)
}
