package syncer

import (
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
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
		if err != nil {
			for _, id := range ids {
				if e.deps.AIAllowedRules(ctx, []string{id}) != nil {
					_ = e.store.QuarantineAIRule(ctx, id, "shared durable revocation")
				}
			}
			return
		}
	}
	for _, record := range records {
		included := false
		for _, id := range ids {
			included = included || id == record.Rule.ID
		}
		if !included || record.Quarantined || record.Rule.Kind != "format" || record.Evidence.Repair == nil {
			continue
		}
		original, er := e.store.AIOriginalInput(ctx, record.Evidence.Repair.Receipt.RequestID)
		if er != nil {
			return learned, er
		}
		output, er := e.store.AIFormatOutput(ctx, record.Evidence.Repair.Receipt.RequestID)
		if er != nil {
			return learned, er
		}
		before, _, er := e.readMergeBody(ctx, original)
		if er != nil {
			return learned, er
		}
		after, _, er := e.readMergeBody(ctx, output)
		if er != nil {
			return learned, er
		}
		historical, er := e.codecForBundle(ctx, record.Bundle)
		if er != nil {
			return learned, er
		}
		baseline := historical.Bundle()
		baseline.ID = ""
		remaining := []model.AILearnedRule{}
		for _, rule := range baseline.Learned {
			if rule.ID != record.Rule.ID {
				remaining = append(remaining, rule)
			}
		}
		baseline.Learned = remaining
		if er = ai.EvaluateFormatRule(baseline, record.Rule, before, after); er != nil {
			if revoke := e.store.QuarantineAIRule(ctx, record.Rule.ID, "confirmed replay failed deterministic invariants"); revoke != nil {
				return learned, revoke
			}
			return learned, model.ErrUnsupportedContent
		}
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
