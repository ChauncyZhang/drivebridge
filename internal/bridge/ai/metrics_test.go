package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	bolt "go.etcd.io/bbolt"
)

func TestBudgetUsageReadsOriginalUTCChargesAndUnknownTokens(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC)
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	limits := config.DefaultAISettings().Budgets
	for _, sample := range []struct {
		at       time.Time
		usage    Usage
		finished bool
	}{
		{base.Add(-time.Nanosecond), Usage{InputTokens: 120, OutputTokens: 90}, true},
		{base, Usage{InputTokens: 13, OutputTokens: 9}, true},
		{base.Add(time.Second), Usage{Unknown: true}, true},
		{base.Add(2 * time.Second), Usage{}, false},
	} {
		id, err := r.ReserveCall(ctx, "original", "diagnose", limits, sample.at)
		if err != nil {
			t.Fatal(err)
		}
		if sample.finished {
			if err := r.FinishCall(ctx, id, sample.usage, sample.at.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := r.FinishCall(ctx, id, Usage{InputTokens: 200}, sample.at.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// An older ledger may retain authoritative charges without all attempt
	// detail. Keep the missing usage visible without inventing token values.
	if err := r.update(ctx, func(tx *bolt.Tx) error {
		return aiPut(tx, "budgets", "day:2026-04-03", budgetCount{Calls: 4})
	}); err != nil {
		t.Fatal(err)
	}
	now := base.Add(30 * time.Second).In(time.FixedZone("UTC-7", -7*3600))
	usage, err := r.BudgetUsage(ctx, 3, now)
	if err != nil {
		t.Fatal(err)
	}
	want := BudgetUsage{
		SchemaVersion: 1,
		DayUTC:        "2026-04-03",
		ResetAt:       base.Add(24 * time.Hour),
		Used:          4, Limit: 3, Remaining: 0,
		InputTokens: 13, OutputTokens: 9, UnknownUsageCalls: 3,
	}
	if usage != want {
		t.Fatalf("budget snapshot: got %+v, want %+v", usage, want)
	}
	limits.DailyCalls = usage.Limit
	if _, err := r.ReserveCall(ctx, "original", "diagnose", limits, now); !errors.Is(err, ErrBudget) {
		t.Fatalf("displayed exhaustion disagreed with reservation: %v", err)
	}
	tomorrow, err := r.BudgetUsage(ctx, limits.DailyCalls, base.Add(24*time.Hour))
	if err != nil || tomorrow.DayUTC != "2026-04-04" || tomorrow.Used != 0 || tomorrow.Remaining != limits.DailyCalls || tomorrow.UnknownUsageCalls != 0 {
		t.Fatalf("next UTC day did not use its own ledger: %+v %v", tomorrow, err)
	}
}
