package ai

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
	"time"
)

type budgetedModel struct {
	client *Client
	repo   *Repository
	cycle  string
	limits config.AIBudgets
}

func (m budgetedModel) Decide(ctx context.Context, r DecisionRequest) (response model.AIResponse, usage Usage, err error) {
	id, err := m.repo.ReserveCall(ctx, m.cycle, r.Kind, m.limits, time.Now())
	if err != nil {
		return
	}
	call, stop, contextErr := m.repo.CallContext(ctx, id)
	if contextErr != nil {
		return response, usage, contextErr
	}
	response, usage, err = m.client.Decide(call, r)
	stop()
	if finish := m.repo.FinishCall(context.WithoutCancel(ctx), id, usage, time.Now()); finish != nil && err == nil {
		err = finish
	}
	return
}

func (r *Repository) EnsureProbe(ctx context.Context, c *Client, s config.AISettings, cycle string) (ProbeResult, error) {
	var cached ProbeResult
	err := r.view(ctx, func(tx *bolt.Tx) error { return aiGet(tx, "meta", "probe", &cached) })
	if err == nil && cached.MatchesLevel(c.Endpoint(), s.Model, s.Revision, s.Revision, s.Mode != "diagnose") {
		return cached, nil
	}
	result, err := c.probeLevel(ctx, budgetedModel{c, r, cycle, s.Budgets}, ProbeRequest{s.Revision, s.Revision}, s.Mode != "diagnose")
	if err != nil {
		return result, err
	}
	err = r.update(ctx, func(tx *bolt.Tx) error { return aiPut(tx, "meta", "probe", result) })
	return result, err
}
