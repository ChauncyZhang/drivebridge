package ai

import (
	"context"
	"encoding/json"
	"math"
	"time"

	bolt "go.etcd.io/bbolt"
)

// RepositoryCycleCharge is the durable counter and effective active use for one
// original cycle at the requested instant. Plans are original opaque IDs.
type RepositoryCycleCharge struct {
	CounterSHA256 string        `json:"counter_sha256,omitempty"`
	Calls         int           `json:"calls"`
	Learning      int           `json:"learning"`
	Spent         time.Duration `json:"spent"`
	Active        time.Duration `json:"active"`
	Plans         []string      `json:"plans,omitempty"`
}

func validCycleChargeQuery(req RepositoryDailyChargeRequest) bool {
	if len(req.Cycles) == 0 && len(req.Entries) == 0 {
		return req.At.IsZero()
	}
	return !req.At.IsZero() && req.At.UTC().Format(time.DateOnly) == req.DayUTC &&
		validBudgetKeys(req.Cycles, "cycle:") && validBudgetKeys(req.Entries, "entry-cycles:")
}

func validBudgetKeys(keys []string, prefix string) bool {
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if key == "" || len(key) > bolt.MaxKeySize-len(prefix) || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func validCycleCharges(req RepositoryDailyChargeRequest, charges map[string]RepositoryCycleCharge) bool {
	if len(req.Cycles) != len(charges) {
		return false
	}
	for _, id := range req.Cycles {
		c, ok := charges[id]
		if !ok || c.Calls < 0 || c.Learning < 0 || c.Spent < 0 || c.Active < c.Spent {
			return false
		}
		if !repositoryHash(c.CounterSHA256) && (c.CounterSHA256 != "" || c.Calls != 0 ||
			c.Learning != 0 || c.Spent != 0 || c.Active != 0 || len(c.Plans) != 0) {
			return false
		}
		plans := map[string]bool{}
		for _, id := range c.Plans {
			if id == "" || plans[id] {
				return false
			}
			plans[id] = true
		}
	}
	return true
}

func readRepositoryCycleCharges(ctx context.Context, tx *bolt.Tx, req RepositoryDailyChargeRequest) (map[string]RepositoryCycleCharge, error) {
	if len(req.Cycles) == 0 {
		return nil, nil
	}
	charges := make(map[string]RepositoryCycleCharge, len(req.Cycles))
	budgets, attempts := tx.Bucket([]byte("budgets")), tx.Bucket([]byte("attempts"))
	for _, cycle := range req.Cycles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if budgets == nil {
			charges[cycle] = RepositoryCycleCharge{}
			continue
		}
		key := []byte("cycle:" + cycle)
		if budgets.Bucket(key) != nil {
			return nil, ErrEvidenceIntegrity
		}
		var count budgetCount
		raw := budgets.Get(key)
		if raw == nil {
			charges[cycle] = RepositoryCycleCharge{}
			continue
		}
		calls, err := decodeDailyCalls(raw)
		if err != nil || json.Unmarshal(raw, &count) != nil || calls != count.Calls || count.Learning < 0 || count.Active < 0 {
			return nil, ErrEvidenceIntegrity
		}
		charges[cycle] = RepositoryCycleCharge{CounterSHA256: hashBytes(raw), Calls: count.Calls, Learning: count.Learning,
			Spent: count.Active, Active: count.Active, Plans: count.Plans}
	}
	if attempts != nil {
		if err := attempts.ForEach(func(id, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var a attempt
			if err := json.Unmarshal(raw, &a); err != nil {
				return err
			}
			c, wanted := charges[a.Cycle]
			if !wanted {
				return nil
			}
			if c.CounterSHA256 == "" || a.ID != string(id) || a.Started.IsZero() || !validKind(a.Kind) {
				return ErrEvidenceIntegrity
			}
			if !a.Finished {
				elapsed, err := outstandingAttemptTime(a, req.At, true)
				if err != nil {
					return err
				}
				if elapsed > time.Duration(math.MaxInt64)-c.Active {
					return ErrEvidenceIntegrity
				}
				c.Active += elapsed
				charges[a.Cycle] = c
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if !validCycleCharges(req, charges) {
		return nil, ErrEvidenceIntegrity
	}
	return charges, ctx.Err()
}
