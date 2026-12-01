package syncer

import (
	"bytes"
	"context"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"time"
)

func ruleRetryEnabled(s config.AISettings, mount model.MountID) bool {
	if !s.UseLearnedRules || s.Mode == "diagnose" {
		return false
	}
	for _, id := range s.AllowedMounts {
		if id == mount {
			return s.Mode == "auto" || s.Mode == "off"
		}
	}
	return false
}
func (d *backgroundDispatcher) admitConfirmedRuleRetries(now time.Time) {
	if now.Before(d.ruleScanAt) || d.e.deps.AISettings == nil {
		return
	}
	d.ruleScanAt = now.Add(5 * time.Second)
	settings, err := d.e.deps.AISettings(d.ctx)
	if err != nil {
		return
	}
	scope, err := d.e.store.Scope(d.ctx)
	if err != nil || !ruleRetryEnabled(settings, scope.MountID) {
		return
	}
	if jobs, err := d.e.store.AIRuleRetryAdmissions(d.ctx); err == nil {
		for _, j := range jobs {
			if _, busy := d.entries[j.EntryID]; !busy {
				d.epoch++
				d.admitWork(j.EntryID, j.Generation, false)
			}
		}
	}
	excluded := []model.EntryID{}
	for id := range d.entries {
		excluded = append(excluded, id)
	}
	for id, until := range d.ruleRetryAfter {
		if now.Before(until) {
			excluded = append(excluded, id)
		} else {
			delete(d.ruleRetryAfter, id)
		}
	}
	candidates, err := d.e.store.AIRuleRetryCandidates(d.ctx, 16, excluded...)
	if err != nil {
		return
	}
	for _, candidate := range candidates {
		c := candidate
		d.epoch++
		d.admitWork(c.EntryID, c.Generation, false)
		d.entries[c.EntryID].ruleCandidate = &c
		d.ruleRetryAfter[c.EntryID] = now.Add(30 * time.Second)
	}
}
func (e *Engine) adoptConfirmedRule(ctx context.Context, c model.AIRuleRetryCandidate) (bool, error) {
	ctx, unlock, err := e.entryLock(ctx, c.EntryID)
	if err != nil {
		return false, err
	}
	defer unlock()
	settings, err := e.deps.AISettings(ctx)
	if err != nil || !ruleRetryEnabled(settings, c.MountID) {
		return false, err
	}
	if e.deps.ShouldSync != nil {
		ok, er := e.deps.ShouldSync(ctx, c.EntryID)
		if er != nil || !ok {
			return false, er
		}
	}
	codec, err := e.codecForBundle(ctx, c.To)
	if err != nil {
		return false, err
	}
	beforeCodec, err := e.codecForBundle(ctx, c.From)
	if err != nil {
		return false, err
	}
	startup, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		return false, err
	}
	if !bytes.Equal(codec.Bundle().Rules, startup.Bundle().Rules) || !bytes.Equal(codec.Bundle().Rules, beforeCodec.Bundle().Rules) {
		return false, nil
	}
	learned, err := e.checkAIBundle(ctx, c.To)
	if err != nil || !learned {
		return false, err
	}
	records, err := e.store.AIRules(ctx)
	if err != nil {
		return false, err
	}
	for _, r := range codec.Bundle().Learned {
		if r.Kind != "format" || r.MountID != c.MountID || r.EntryID != "" && r.EntryID != c.EntryID {
			return false, nil
		}
		proven := false
		for _, rec := range records {
			if rec.Rule.ID == r.ID && !rec.Quarantined && rec.Evidence.Repair != nil {
				proven = true
			}
		}
		if !proven {
			return false, nil
		}
	}
	raw, _, err := e.readMergeBody(ctx, c.Local)
	if err != nil {
		return false, err
	}
	after, err := codec.Normalize(raw)
	if err != nil || bytes.Equal(raw, after) {
		return false, e.store.RejectAIRuleRetry(ctx, c, "unsupported_result")
	}
	proof, err := beforeCodec.CheckTransform(raw, after)
	if err != nil {
		return false, e.store.RejectAIRuleRetry(ctx, c, "content_not_preserved")
	}
	if _, err = codec.Encode(after); err != nil {
		return false, e.store.RejectAIRuleRetry(ctx, c, "unsupported_result")
	}
	err = e.withAIAdmission(ctx, func(ctx context.Context) error {
		current, er := e.deps.AISettings(ctx)
		if er != nil {
			return er
		}
		if current.PolicyRevision != settings.PolicyRevision || !ruleRetryEnabled(current, c.MountID) {
			return model.ErrVersionChanged
		}
		if _, er = e.checkAIBundle(ctx, c.To); er != nil {
			return er
		}
		return e.store.AcceptAIRuleRetry(ctx, c, proof.Losses)
	})
	return err == nil, err
}
func (e *Engine) AIRuleResolutions(ctx context.Context) ([]model.AIRuleResolution, error) {
	return e.store.AIRuleResolutions(ctx)
}
