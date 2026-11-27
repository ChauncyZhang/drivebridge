package ai

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	bolt "go.etcd.io/bbolt"
)

var ErrBudget = errors.New("AI automatic budget exhausted")

type BudgetLimit struct {
	Dimension string `json:"dimension"`
	Used      int64  `json:"used"`
	Limit     int64  `json:"limit"`
}
type BudgetError struct{ BudgetLimit }

func (e *BudgetError) Error() string { return ErrBudget.Error() }
func (e *BudgetError) Unwrap() error { return ErrBudget }
func budgetLimit(dimension string, used, limit int64) error {
	return &BudgetError{BudgetLimit{dimension, used, limit}}
}

type budgetCount struct {
	Plans    []string
	Calls    int
	Learning int
	Active   time.Duration
}
type attempt struct {
	Budget          time.Duration
	ID, Cycle, Kind string
	Started         time.Time
	Finished        bool
	Usage           Usage
}

func (r *Repository) ReserveCall(ctx context.Context, cycle, kind string, limits config.AIBudgets, now time.Time) (id string, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	if cycle == "" || !validKind(kind) {
		return "", ErrBudget
	}
	err = r.db.Update(func(tx *bolt.Tx) error {
		dayKey := "day:" + now.UTC().Format("2006-01-02")
		cycleKey := "cycle:" + cycle
		var day, c budgetCount
		for key, dst := range map[string]*budgetCount{dayKey: &day, cycleKey: &c} {
			if err := aiGet(tx, "budgets", key, dst); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		active := c.Active
		if err := tx.Bucket([]byte("attempts")).ForEach(func(_, raw []byte) error {
			var a attempt
			if err := json.Unmarshal(raw, &a); err != nil {
				return err
			}
			if a.Cycle == cycle && !a.Finished {
				elapsed := now.Sub(a.Started)
				if elapsed > 90*time.Second {
					elapsed = 90 * time.Second
				}
				if elapsed > 0 {
					active += elapsed
				}
			}
			return nil
		}); err != nil {
			return err
		}
		learning := kind == "learn_rule"
		if day.Calls >= limits.DailyCalls {
			return budgetLimit("daily_calls", int64(day.Calls), int64(limits.DailyCalls))
		}
		if active >= 5*time.Minute {
			return budgetLimit("cycle_active_seconds", int64(active/time.Second), 300)
		}
		if !learning && c.Calls >= limits.CycleCalls {
			return budgetLimit("cycle_calls", int64(c.Calls), int64(limits.CycleCalls))
		}
		if learning && c.Learning >= limits.LearningCalls {
			return budgetLimit("learning_calls", int64(c.Learning), int64(limits.LearningCalls))
		}
		day.Calls++
		if learning {
			c.Learning++
		} else {
			c.Calls++
		}
		if err := aiPut(tx, "budgets", dayKey, day); err != nil {
			return err
		}
		if err := aiPut(tx, "budgets", cycleKey, c); err != nil {
			return err
		}
		id = uuid.NewString()
		return aiPut(tx, "attempts", id, attempt{ID: id, Cycle: cycle, Kind: kind, Started: now, Budget: min(90*time.Second, 5*time.Minute-active)})
	})
	return
}
func (r *Repository) FinishCall(ctx context.Context, id string, usage Usage, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.db.Update(func(tx *bolt.Tx) error {
		var a attempt
		if err := aiGet(tx, "attempts", id, &a); err != nil {
			return err
		}
		if a.Finished {
			return nil
		}
		var count budgetCount
		if err := aiGet(tx, "budgets", "cycle:"+a.Cycle, &count); err != nil {
			return err
		}
		elapsed := now.Sub(a.Started)
		if elapsed < 0 {
			elapsed = 0
		}
		if elapsed > 90*time.Second {
			elapsed = 90 * time.Second
		}
		count.Active += elapsed
		a.Finished = true
		a.Usage = usage
		if err := aiPut(tx, "budgets", "cycle:"+a.Cycle, count); err != nil {
			return err
		}
		return aiPut(tx, "attempts", id, a)
	})
}

func (r *Repository) CallContext(ctx context.Context, id string) (context.Context, context.CancelFunc, error) {
	var a attempt
	err := r.db.View(func(tx *bolt.Tx) error { return aiGet(tx, "attempts", id, &a) })
	if err != nil {
		return ctx, func() {}, err
	}
	remaining := a.Budget - time.Since(a.Started)
	if remaining <= 0 {
		return ctx, func() {}, ErrBudget
	}
	call, cancel := context.WithTimeout(ctx, remaining)
	return call, cancel, nil
}
func (r *Repository) ReservePlan(ctx context.Context, cycle, plan string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.db.Update(func(tx *bolt.Tx) error {
		var c budgetCount
		key := "cycle:" + cycle
		if er := aiGet(tx, "budgets", key, &c); er != nil && !errors.Is(er, ErrNotFound) {
			return er
		}
		for _, id := range c.Plans {
			if id == plan {
				return nil
			}
		}
		if len(c.Plans) >= 3 {
			return budgetLimit("candidate_plans", int64(len(c.Plans)), 3)
		}
		c.Plans = append(c.Plans, plan)
		return aiPut(tx, "budgets", key, c)
	})
}
func (r *Repository) ReserveEntryCycle(ctx context.Context, entry, cycle string, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.db.Update(func(tx *bolt.Tx) error {
		key := "entry-cycles:" + entry
		cycles := map[string]time.Time{}
		if er := aiGet(tx, "budgets", key, &cycles); er != nil && !errors.Is(er, ErrNotFound) {
			return er
		}
		for id, at := range cycles {
			if now.Sub(at) >= 24*time.Hour {
				delete(cycles, id)
			}
		}
		if _, ok := cycles[cycle]; ok {
			return nil
		}
		if len(cycles) >= 3 {
			return budgetLimit("entry_cycles_24h", int64(len(cycles)), 3)
		}
		cycles[cycle] = now
		return aiPut(tx, "budgets", key, cycles)
	})
}
