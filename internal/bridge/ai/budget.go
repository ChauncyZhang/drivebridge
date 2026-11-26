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

type budgetCount struct {
	Calls    int
	Learning int
	Active   time.Duration
}
type attempt struct {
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
		if day.Calls >= limits.DailyCalls || active >= 5*time.Minute || (!learning && c.Calls >= limits.CycleCalls) || (learning && c.Learning >= limits.LearningCalls) {
			return ErrBudget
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
		return aiPut(tx, "attempts", id, attempt{ID: id, Cycle: cycle, Kind: kind, Started: now})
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
