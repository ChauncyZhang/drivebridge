package ai

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
)

// A newer policy fences the old admission request. Observe the original job
// before selecting a current action; unconfirmed cloud operations can only
// lead to observation, never a replacement upload. The old request stays exact.
func (p *Pipeline) recheckPolicyRecovery(ctx context.Context, t Task, s config.AISettings) (Task, bool, error) {
	if !absentOriginalJobAdmission(t) || s.PolicyRevision <= t.Recovery.Expected.PolicyRevision {
		return t, false, nil
	}
	port, ok := p.Worker.(RecoveryProgressPort)
	if !ok {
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
		if err = p.archiveRecovery(ctx, &t, r, "observation_superseded"); err != nil {
			return t, true, err
		}
		continuation := acceptedApplyContinuation(t)
		t.Recovery, t.CompletedRecovery = nil, nil
		t.State, t.LastError = "waiting_recheck", "original_f3_pending_resolution"
		if continuation {
			t.State, t.LastError = "verifying", "original_repair_f3_pending"
		}
		return t, true, nil
	}
	if !currentReadProgress(t, progress, s, true) || acceptedApplyContinuation(t) && progress.PlanKind != "recover" {
		return t, false, nil
	}
	if err = p.archiveRecovery(ctx, &t, r, "policy_revalidated"); err != nil {
		return t, true, err
	}
	t.CompletedRecovery = nil
	t.LastError = "original_job_policy_revalidated"
	next, err := p.advanceOriginalRecovery(t, progress)
	return next, true, err
}
