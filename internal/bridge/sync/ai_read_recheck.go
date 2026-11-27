package syncer

import (
	"context"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
)

// RecheckAIReadRecovery never executes the old action or admits a new job. It
// consults the original read's deadline, then observes current original-job
// progress under current authorization. The runner owns the next persisted phase.
func (e *Engine) RecheckAIReadRecovery(ctx context.Context, req model.AIRecoveryRequest) (out model.AIReadRecoveryObservation, err error) {
	if err = e.check(ctx); err != nil {
		return
	}
	s, err := e.aiSettings(ctx, req.Expected.Target.MountID)
	if err != nil {
		return out, err
	}
	if s.Mode != "auto" {
		return out, model.ErrUnsupportedContent
	}
	if e.deps.AIRequestAllowed != nil {
		if err = e.deps.AIRequestAllowed(ctx, req.ActionID); err != nil {
			return out, err
		}
	}
	out.ActionID, out.ActionHash, out.Expected = req.ActionID, req.ActionHash, req.Expected
	out.RetryAt, err = e.store.AIReadRecoveryRecheck(ctx, req)
	if errors.Is(err, model.ErrGenerationChanged) {
		out.Progress = &model.AIRecoveryProgress{Stale: true}
		return out, nil
	}
	if err != nil || e.now().Before(out.RetryAt) {
		return
	}
	progress, err := e.AIRecoveryProgress(ctx, req.Expected)
	if err == nil {
		out.Progress = &progress
		if progress.RetryAt.After(out.RetryAt) {
			out.RetryAt = progress.RetryAt
		}
	}
	return out, err
}
