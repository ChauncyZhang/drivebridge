package ai

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	bolt "go.etcd.io/bbolt"
)

// BudgetUsage describes local charges and reported usage for one UTC day.
// String-encoded token totals keep their full precision for browser clients.
type BudgetUsage struct {
	SchemaVersion     int       `json:"schema_version"`
	DayUTC            string    `json:"day_utc"`
	ResetAt           time.Time `json:"reset_at"`
	Used              int       `json:"used"`
	Limit             int       `json:"limit"`
	Remaining         int       `json:"remaining"`
	InputTokens       int64     `json:"input_tokens,string"`
	OutputTokens      int64     `json:"output_tokens,string"`
	UnknownUsageCalls int       `json:"unknown_usage_calls"`
}

func (r *Repository) BudgetUsage(ctx context.Context, dailyLimit int, now time.Time) (BudgetUsage, error) {
	start := now.UTC().Truncate(24 * time.Hour)
	out := BudgetUsage{SchemaVersion: 1, DayUTC: start.Format("2006-01-02"), ResetAt: start.Add(24 * time.Hour), Limit: dailyLimit}
	err := r.withBudgetAdmission(ctx, coordinatedBudgetRequest(now, false), func(ctx context.Context, usage CoordinatedBudgetUsage, _ func(context.Context, string) error) error {
		external := usage.DailyCalls
		return r.view(ctx, func(tx *bolt.Tx) error {
			var day budgetCount
			if err := aiGet(tx, "budgets", "day:"+out.DayUTC, &day); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if day.Calls < 0 || dailyLimit < 1 || external < 0 || external > math.MaxInt-day.Calls {
				return ErrEvidenceIntegrity
			}
			out.Used = day.Calls + external
			out.Remaining = max(0, dailyLimit-out.Used)
			known, attempts := 0, 0
			if err := tx.Bucket([]byte("attempts")).ForEach(func(_, raw []byte) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				var a attempt
				if err := json.Unmarshal(raw, &a); err != nil {
					return err
				}
				if a.Started.Before(start) || !a.Started.Before(out.ResetAt) {
					return nil
				}
				attempts++
				if !a.Finished || a.Usage.Unknown {
					return nil
				}
				input, output := a.Usage.InputTokens, a.Usage.OutputTokens
				if input < 0 || output < 0 || input > math.MaxInt64-out.InputTokens || output > math.MaxInt64-out.OutputTokens {
					return ErrEvidenceIntegrity
				}
				out.InputTokens += input
				out.OutputTokens += output
				known++
				return nil
			}); err != nil {
				return err
			}
			if attempts > day.Calls {
				return ErrEvidenceIntegrity
			}
			// Unfinished reservations and historical charges without details
			// use budget even when their token totals cannot be verified.
			out.UnknownUsageCalls = out.Used - known
			return ctx.Err()
		})
	})
	if err != nil {
		return BudgetUsage{}, err
	}
	return out, nil
}
