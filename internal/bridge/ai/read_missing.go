package ai

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

// Archive the complete request before replacing it, including requests that
// never reached a worker and therefore have no worker-owned intent record.
func (p *Pipeline) archiveRecovery(ctx context.Context, t *Task, r model.AIRecoveryRequest, outcome string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	id, err := p.Repository.PutArtifact(ctx, raw)
	if err != nil {
		return err
	}
	for _, previous := range t.Previous {
		if previous.ActionID == r.ActionID && previous.Outcome == outcome && len(previous.EvidenceRefs) == 1 && previous.EvidenceRefs[0] == id {
			return nil
		}
	}
	t.Previous = append(t.Previous, model.AIActionResult{ActionID: r.ActionID, Outcome: outcome, EvidenceRefs: []string{id}})
	return nil
}

// Explicit absence permits current original-job observation; unknown receipts
// never take this path. It neither invents a read receipt nor resends a write.
func (p *Pipeline) recheckAbsentRead(ctx context.Context, t Task, s config.AISettings) (Task, bool, error) {
	port, ok := p.Worker.(RecoveryProgressPort)
	if !ok || !readonlyRefreshIntent(t) || t.Recovery.Expected.Target.JobID == "" {
		return t, false, nil
	}
	r := *t.Recovery
	progress, err := port.AIRecoveryProgress(ctx, r.Expected)
	if err != nil {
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
		if t.OriginalFailure == nil || t.OriginalFailure.SourceBinding == "" {
			return t, false, nil
		}
		if err = p.archiveRecovery(ctx, &t, r, "not_admitted"); err != nil {
			return t, true, err
		}
		t.Recovery, t.CompletedRecovery = nil, nil
		t.State, t.LastError = "waiting_recheck", "original_f3_pending_resolution"
		return t, true, nil
	}
	if !currentReadProgress(t, progress, s, false) {
		return t, false, nil
	}
	if err = p.archiveRecovery(ctx, &t, r, "not_admitted"); err != nil {
		return t, true, err
	}
	if progress.Capture.Expected == r.Expected && progress.NextAction == "" && progress.PlanKind == "recover" {
		t.State, t.LastError = "executing_recovery", "undelivered_read_retry"
		return t, true, nil
	}
	t.CompletedRecovery = nil
	t.LastError = "undelivered_read_revalidated"
	next, err := p.advanceOriginalRecovery(t, progress)
	return next, true, err
}
