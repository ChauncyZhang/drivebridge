package syncer

import (
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/model"
)

func (e *Engine) checkAIBundle(ctx context.Context, ref model.AIBundleRef) (learned bool, err error) {
	if ref.ID == "" {
		return false, nil
	}
	codec, err := e.codecForBundle(ctx, ref)
	if err != nil {
		return false, err
	}
	ids := []string{}
	for _, r := range codec.Bundle().Learned {
		ids = append(ids, r.ID)
	}
	learned = len(ids) > 0
	quarantined, err := e.store.AIQuarantined(ctx, ref)
	if err != nil {
		return learned, err
	}
	if quarantined {
		return learned, model.ErrUnsupportedContent
	}
	records, err := e.store.AIRules(ctx)
	if err != nil {
		return learned, err
	}
	for _, r := range records {
		if r.Quarantined {
			for _, id := range ids {
				if id == r.Rule.ID {
					return learned, model.ErrUnsupportedContent
				}
			}
		}
	}
	if e.deps.AIAllowedRules != nil {
		err = e.deps.AIAllowedRules(ctx, ids)
	}
	return
}
func (e *Engine) pauseAIAdmission(ctx context.Context, job model.Job, code string) {
	journal, err := e.store.Journal(ctx, job.ID)
	if err != nil {
		return
	}
	if journal.Job.State == model.StatusQueued {
		_, _, err = e.store.Prepare(ctx, job.ID)
		if err != nil {
			return
		}
	}
	_ = e.store.PauseJob(ctx, job.ID, model.StatusBlocked, code)
}
func (e *Engine) currentPlanBundle(ctx context.Context, job model.Job, settingsUse bool) (model.AIBundleRef, error) {
	_, err := e.checkAIBundle(ctx, job.Bundle)
	if errors.Is(err, model.ErrUnsupportedContent) || !settingsUse && job.Bundle.ID != "" {
		return e.installStartupAIBundle(ctx)
	}
	return job.Bundle, err
}
