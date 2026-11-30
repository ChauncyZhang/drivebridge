package ai

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
	"time"
)

type budgetedModel struct {
	client    *Client
	repo      *Repository
	cycle     string
	limits    config.AIBudgets
	probeTask *Task
}

func (m budgetedModel) Decide(ctx context.Context, r DecisionRequest) (response model.AIResponse, usage Usage, err error) {
	var id string
	if m.probeTask != nil {
		id, err = m.repo.reserveConnectionProbeCall(ctx, *m.probeTask, r.Kind, m.limits, time.Now())
	} else {
		id, err = m.repo.ReserveCall(ctx, m.cycle, r.Kind, m.limits, time.Now())
	}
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
	result, err := c.probeLevel(ctx, budgetedModel{client: c, repo: r, cycle: cycle, limits: s.Budgets}, ProbeRequest{s.Revision, s.Revision}, s.Mode != "diagnose")
	if err != nil {
		return result, err
	}
	if c.options.CheckPolicy != nil {
		if err := c.options.CheckPolicy(ctx); err != nil {
			return result, err
		}
	}
	err = r.update(ctx, func(tx *bolt.Tx) error { return aiPut(tx, "meta", "probe", result) })
	return result, err
}

func (r *Repository) EnsureConnectionProbe(ctx context.Context, c *Client, s config.AISettings, t Task) (ProbeResult, error) {
	if _, _, err := r.connectionProbeInfo(ctx, t); err != nil {
		return ProbeResult{}, err
	}
	if t.CancellationRequested || terminal(t.State) || s.Mode == "off" {
		return ProbeResult{}, ErrTaskChanged
	}
	var cached ProbeResult
	err := r.view(ctx, func(tx *bolt.Tx) error { return aiGet(tx, "meta", "probe", &cached) })
	if err == nil && cached.MatchesLevel(c.Endpoint(), s.Model, s.Revision, s.Revision, s.Mode != "diagnose") {
		return cached, nil
	}
	result, err := c.probeLevel(ctx, budgetedModel{client: c, repo: r, cycle: t.CycleID, limits: s.Budgets, probeTask: &t}, ProbeRequest{s.Revision, s.Revision}, s.Mode != "diagnose")
	if err != nil {
		return result, err
	}
	if c.options.CheckPolicy != nil {
		if err := c.options.CheckPolicy(ctx); err != nil {
			return result, err
		}
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		var current Task
		if err := aiGet(tx, "tasks", t.ID, &current); err != nil {
			return err
		}
		if hashJSON(current) != hashJSON(t) || !r.connectionProbeOwnedTx(tx, current) {
			return ErrTaskChanged
		}
		return aiPut(tx, "meta", "probe", result)
	})
	return result, err
}
