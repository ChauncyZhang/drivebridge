package ai

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func readonlyRefreshIntent(t Task) bool {
	r := t.Recovery
	if r == nil || t.Capture == nil || r.Expected != t.Capture.Expected || uuid.Validate(r.ActionID) != nil || r.ActionHash != RecoveryHash(*r) || r.Action.DescriptorVersion != 1 || r.Expected.Target.NamespaceID != "" || r.Expected.Target.Type == "namespace_op" || r.Expected.Target.Type != t.Target.Type || r.Expected.Target.ProfileID != t.Target.ProfileID || r.Expected.Target.MountID != t.Target.MountID || r.Expected.Target.EntryID != t.Target.EntryID || t.Target.JobID != "" && r.Expected.Target.JobID != t.Target.JobID || r.Expected.IdentityDigest == "" || len(r.Expected.InputHash) != 64 || r.Action.Arguments.EntryID != r.Expected.Target.EntryID || r.Action.Arguments.Remote != "" || r.Action.Arguments.OperationID != "" || r.Action.Arguments.DiagnosticCycle != "" && r.Action.Arguments.DiagnosticCycle != r.Expected.Target.DiagnosticCycle {
		return false
	}
	if _, err := hex.DecodeString(r.Expected.InputHash); err != nil {
		return false
	}
	return r.Action.DescriptorID == "refresh_document" || r.Action.DescriptorID == "refresh_metadata"
}

func (p *Pipeline) recheckReadRecovery(ctx context.Context, t Task, s config.AISettings) (Task, bool, error) {
	port, ok := p.Worker.(ReadRecoveryObservationPort)
	if !ok || !readonlyRefreshIntent(t) {
		return t, false, nil
	}
	r := *t.Recovery
	observation, err := port.RecheckAIReadRecovery(ctx, r)
	if err != nil || observation.ActionID != r.ActionID || observation.ActionHash != r.ActionHash || observation.Expected != r.Expected {
		return t, false, nil
	}
	if time.Now().Before(observation.RetryAt) {
		t.NextAt = observation.RetryAt
		t.LastError = "awaiting_original_read_cooldown"
		return t, true, nil
	}
	progress := observation.Progress
	if progress == nil {
		return t, false, nil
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
		t.Previous = append(t.Previous, model.AIActionResult{ActionID: r.ActionID, Outcome: "observation_superseded"})
		t.Recovery, t.CompletedRecovery = nil, nil
		t.State, t.LastError = "waiting_recheck", "original_f3_pending_resolution"
		return t, true, nil
	}
	if !currentReadProgress(t, *progress, s, true) {
		return t, false, nil
	}
	t.Previous = append(t.Previous, model.AIActionResult{ActionID: r.ActionID, Outcome: "observation_superseded"})
	t.CompletedRecovery = nil
	t.LastError = "original_read_revalidated"
	next, advanceErr := p.advanceOriginalRecovery(t, *progress)
	return next, true, advanceErr
}

func currentReadProgress(t Task, progress model.AIRecoveryProgress, s config.AISettings, changed bool) bool {
	c, r := progress.Capture, t.Recovery
	if c == nil || r == nil || t.Capture == nil || c.Expected.Target != r.Expected.Target || c.Expected.Generation != r.Expected.Generation || c.Expected.IdentityDigest != r.Expected.IdentityDigest || c.Expected.PolicyRevision != s.PolicyRevision || c.Kind != t.Capture.Kind || len(c.Expected.InputHash) != 64 || changed && c.Expected.PolicyRevision == r.Expected.PolicyRevision && CaptureEpoch(*c) == CaptureEpoch(*t.Capture) {
		return false
	}
	if _, err := hex.DecodeString(c.Expected.InputHash); err != nil {
		return false
	}
	if progress.PlanKind != "recover" && progress.PlanKind != "merge" && progress.PlanKind != "convert" || progress.NextAction != "" && progress.PlanKind != "recover" {
		return false
	}
	if progress.NextAction != "" {
		known := false
		for _, d := range ScopedRecoveryDescriptors(c.Kind, RecoveryDescriptors(false)) {
			known = known || d.ID == progress.NextAction
		}
		if !known {
			return false
		}
	}
	return true
}

func (p *Pipeline) advanceOriginalRecovery(t Task, progress model.AIRecoveryProgress) (Task, error) {
	t.Capture = progress.Capture
	t.Recovery = nil
	if t.Capture == nil {
		return p.workerError(t, model.ErrVersionChanged)
	}
	if progress.NextAction != "" {
		t.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: t.Capture.Expected, FailureCause: t.Capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: progress.NextAction, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: t.Capture.Expected.Target.EntryID}, ExpectedEffect: "verify implemented descriptor postconditions"}}
		t.Recovery.ActionHash = RecoveryHash(*t.Recovery)
		t.State = "executing_recovery"
	} else if progress.PlanKind == "merge" || progress.PlanKind == "convert" {
		t.State = "planning"
		t.Failure = "conflict"
		if progress.PlanKind == "convert" {
			t.Failure = "unsupported_content"
		}
	} else {
		t.State = "recovering"
	}
	return t, nil
}
