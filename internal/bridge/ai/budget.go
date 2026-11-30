package ai

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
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
	EvaluationOwner *evaluationChargeTask      `json:"evaluation_owner,omitempty"`
	Exchange        *evaluationAttemptExchange `json:"exchange,omitempty"`
}

func (r *Repository) ReserveCall(ctx context.Context, cycle, kind string, limits config.AIBudgets, now time.Time) (id string, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	if cycle == "" || !validKind(kind) {
		return "", ErrBudget
	}
	err = r.updateWithBudgetAdmission(ctx, now, []string{cycle}, &id, func(tx *bolt.Tx, external CoordinatedBudgetUsage) error {
		day, c, active, err := callBudgetTx(tx, cycle, kind, limits, now, external)
		if err != nil {
			return err
		}
		id, err = reserveCallTx(tx, cycle, kind, now, day, c, active)
		return err
	})
	return
}

func reserveCallTx(tx *bolt.Tx, cycle, kind string, now time.Time, day, c budgetCount, active time.Duration) (string, error) {
	dayKey := "day:" + now.UTC().Format("2006-01-02")
	cycleKey := "cycle:" + cycle
	day.Calls++
	if kind == "learn_rule" {
		c.Learning++
	} else {
		c.Calls++
	}
	if err := aiPut(tx, "budgets", dayKey, day); err != nil {
		return "", err
	}
	if err := aiPut(tx, "budgets", cycleKey, c); err != nil {
		return "", err
	}
	id := uuid.NewString()
	return id, aiPut(tx, "attempts", id, attempt{ID: id, Cycle: cycle, Kind: kind, Started: now, Budget: min(90*time.Second, 5*time.Minute-active)})
}

// Shared read-only admission check: waking a task cannot charge a model call or
// use a different interpretation of its original durable budget.
func callBudgetTx(tx *bolt.Tx, cycle, kind string, limits config.AIBudgets, now time.Time, external CoordinatedBudgetUsage, aliases ...string) (day, c budgetCount, active time.Duration, err error) {
	for key, dst := range map[string]*budgetCount{"day:" + now.UTC().Format("2006-01-02"): &day, "cycle:" + cycle: &c} {
		if e := aiGet(tx, "budgets", key, dst); e != nil && !errors.Is(e, ErrNotFound) {
			return day, c, active, e
		}
	}
	valid := func(v budgetCount) bool { return v.Calls >= 0 && v.Learning >= 0 && v.Active >= 0 }
	if !valid(day) || !valid(c) || external.DailyCalls < 0 || external.DailyCalls > math.MaxInt-day.Calls {
		return day, c, active, ErrEvidenceIntegrity
	}
	total := c
	cycles := map[string]bool{cycle: true}
	for _, alias := range aliases {
		if cycles[alias] {
			continue
		}
		cycles[alias] = true
		var prior budgetCount
		if e := aiGet(tx, "budgets", "cycle:"+alias, &prior); e != nil && !errors.Is(e, ErrNotFound) {
			return day, c, active, e
		}
		maxInt := int(^uint(0) >> 1)
		if !valid(prior) || prior.Calls > maxInt-total.Calls || prior.Learning > maxInt-total.Learning || prior.Active > time.Duration(1<<63-1)-total.Active {
			return day, c, active, ErrEvidenceIntegrity
		}
		total.Calls += prior.Calls
		total.Learning += prior.Learning
		total.Active += prior.Active
	}
	if external.CycleCalls < 0 || external.CycleCalls > math.MaxInt-total.Calls ||
		external.LearningCalls < 0 || external.LearningCalls > math.MaxInt-total.Learning ||
		external.CycleActive < 0 || external.CycleActive > time.Duration(math.MaxInt64)-total.Active {
		return day, c, active, ErrEvidenceIntegrity
	}
	total.Calls += external.CycleCalls
	total.Learning += external.LearningCalls
	active = total.Active + external.CycleActive
	if err = tx.Bucket([]byte("attempts")).ForEach(func(_, raw []byte) error {
		var a attempt
		if err := json.Unmarshal(raw, &a); err != nil {
			return err
		}
		if cycles[a.Cycle] && !a.Finished {
			elapsed, err := outstandingAttemptTime(a, now, external.coordinated)
			if err != nil {
				return err
			}
			if elapsed > time.Duration(1<<63-1)-active {
				return ErrEvidenceIntegrity
			}
			active += elapsed
		}
		return nil
	}); err != nil {
		return
	}
	switch {
	case day.Calls+external.DailyCalls >= limits.DailyCalls:
		err = budgetLimit("daily_calls", int64(day.Calls+external.DailyCalls), int64(limits.DailyCalls))
	case active >= 5*time.Minute:
		err = budgetLimit("cycle_active_seconds", int64(active/time.Second), 300)
	case kind != "learn_rule" && total.Calls >= limits.CycleCalls:
		err = budgetLimit("cycle_calls", int64(total.Calls), int64(limits.CycleCalls))
	case kind == "learn_rule" && total.Learning >= limits.LearningCalls:
		err = budgetLimit("learning_calls", int64(total.Learning), int64(limits.LearningCalls))
	}
	return
}

// A native process reserves the outstanding model deadline so two original
// sources cannot both spend the last part of the same cycle's active time.
func outstandingAttemptTime(a attempt, now time.Time, coordinated bool) (time.Duration, error) {
	if !coordinated {
		return max(0, min(90*time.Second, now.Sub(a.Started))), nil
	}
	if a.Budget <= 0 || a.Budget > 90*time.Second {
		return 0, ErrEvidenceIntegrity
	}
	return a.Budget, nil
}

func (r *Repository) FinishCall(ctx context.Context, id string, usage Usage, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.update(ctx, func(tx *bolt.Tx) error {
		return r.finishCallTx(tx, id, usage, now)
	})
}

func (r *Repository) finishCallTx(tx *bolt.Tx, id string, usage Usage, now time.Time) error {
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
	maximum := 90 * time.Second
	if r.protection != nil && r.protection.chargeFence != nil {
		if a.Budget <= 0 || a.Budget > maximum {
			return ErrEvidenceIntegrity
		}
		maximum = a.Budget
	}
	elapsed := max(0, min(maximum, now.Sub(a.Started)))
	if count.Active < 0 || elapsed > time.Duration(math.MaxInt64)-count.Active {
		return ErrEvidenceIntegrity
	}
	count.Active += elapsed
	a.Finished = true
	a.Usage = usage
	if err := aiPut(tx, "budgets", "cycle:"+a.Cycle, count); err != nil {
		return err
	}
	return aiPut(tx, "attempts", id, a)
}

func (r *Repository) CallContext(ctx context.Context, id string) (context.Context, context.CancelFunc, error) {
	var a attempt
	err := r.view(ctx, func(tx *bolt.Tx) error { return aiGet(tx, "attempts", id, &a) })
	if err != nil {
		return ctx, func() {}, err
	}
	now := time.Now()
	deadline := a.Started.Add(a.Budget)
	if r.budgetAdmission != nil {
		start := a.Started.UTC().Truncate(24 * time.Hour)
		next := start.Add(24 * time.Hour)
		if now.Before(start) || !now.Before(next) {
			return ctx, func() {}, model.ErrVersionChanged
		}
		if next.Before(deadline) {
			deadline = next
		}
	}
	if !now.Before(deadline) {
		return ctx, func() {}, ErrBudget
	}
	call, cancel := context.WithDeadline(ctx, deadline)
	if a.EvaluationOwner != nil {
		call = context.WithValue(call, evaluationExchangeKey{}, evaluationExchangeRecorder{repo: r, attemptID: id})
	}
	return call, cancel, nil
}
func (r *Repository) ReservePlan(ctx context.Context, cycle, plan string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.protection != nil && r.protection.chargeFence != nil {
		if r.budgetAdmission == nil {
			return ErrRepositoryProtectionRequired
		}
		if cycle == "" || plan == "" {
			return ErrBudget
		}
	}
	request := coordinatedBudgetRequest(time.Now().UTC(), true, cycle)
	return r.withBudgetAdmission(ctx, request, func(ctx context.Context, used CoordinatedBudgetUsage, seal func(context.Context, string) error) error {
		created := false
		err := r.update(ctx, func(tx *bolt.Tx) error {
			var c budgetCount
			key := "cycle:" + cycle
			if er := aiGet(tx, "budgets", key, &c); er != nil && !errors.Is(er, ErrNotFound) {
				return er
			}
			plans := make(map[string]bool, len(c.Plans)+len(used.CyclePlans))
			for _, id := range c.Plans {
				plans[id] = true
			}
			for _, id := range used.CyclePlans {
				plans[id] = true
			}
			if plans[plan] {
				return nil
			}
			if len(plans) >= 3 {
				return budgetLimit("candidate_plans", int64(len(plans)), 3)
			}
			c.Plans = append(c.Plans, plan)
			created = true
			return aiPut(tx, "budgets", key, c)
		})
		if err != nil || !created || seal == nil {
			return err
		}
		return seal(ctx, "")
	})
}

func (r *Repository) ReserveEntryCycle(ctx context.Context, entry, cycle string, now time.Time) error {
	if r.protection != nil && r.protection.chargeFence != nil {
		if r.budgetAdmission == nil {
			return ErrRepositoryProtectionRequired
		}
		if entry == "" || cycle == "" || now.IsZero() {
			return ErrBudget
		}
		return r.reserveCoordinatedEntryCycle(ctx, []string{entry}, cycle, now)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.update(ctx, func(tx *bolt.Tx) error {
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

// The oldest supported key used EntryID alone. A verified binding must carry
// those actual reservations into the later mount+entry key before reuse. This
// is same-repository lineage; global/cross-config quota adoption is separate.
func (r *Repository) reserveTaskEntryCycle(ctx context.Context, task Task, now time.Time) error {
	key := hashJSON([]any{task.Target.MountID, task.Target.EntryID})
	if r.protection != nil && r.protection.chargeFence != nil {
		if r.budgetAdmission == nil {
			return ErrRepositoryProtectionRequired
		}
		var resource string
		if task.TargetBinding != "" {
			if task.targetBinding == nil || task.targetBinding.cycleID != task.CycleID {
				return ErrEvidenceIntegrity
			}
			resource = task.targetBinding.Proof.ResourceHash
		}
		if task.Capture != nil && task.Capture.ResourceHash != "" {
			captured, target := task.Capture.Expected.Target, task.ActionTarget()
			if captured.EntryID != target.EntryID || captured.MountID != target.MountID ||
				captured.ProfileID != "" && target.ProfileID != "" && captured.ProfileID != target.ProfileID {
				return model.ErrIdentityChanged
			}
			if !repositoryHash(task.Capture.ResourceHash) {
				return ErrEvidenceIntegrity
			}
			if resource != "" && resource != task.Capture.ResourceHash {
				return model.ErrVersionChanged
			}
			resource = task.Capture.ResourceHash
		}
		keys := []string{key}
		if task.Target.EntryID != "" {
			keys = append(keys, string(task.Target.EntryID))
		}
		if resource != "" {
			keys = append(keys, "provider:"+resource)
		}
		return r.reserveCoordinatedEntryCycle(ctx, keys, task.CycleID, now)
	}
	if task.TargetBinding == "" {
		return r.ReserveEntryCycle(ctx, key, task.CycleID, now)
	}
	if task.targetBinding == nil || task.targetBinding.cycleID != task.CycleID {
		return ErrEvidenceIntegrity
	}
	return r.update(ctx, func(tx *bolt.Tx) error {
		keys := []string{"entry-cycles:" + string(task.Target.EntryID), "entry-cycles:" + key}
		merged := map[string]time.Time{}
		for _, key := range keys {
			var cycles map[string]time.Time
			if e := aiGet(tx, "budgets", key, &cycles); e != nil && !errors.Is(e, ErrNotFound) {
				return e
			}
			for id, at := range cycles {
				if now.Sub(at) < 24*time.Hour && (merged[id].IsZero() || at.After(merged[id])) {
					merged[id] = at
				}
			}
		}
		if _, exists := merged[task.CycleID]; !exists {
			if len(merged) >= 3 {
				return budgetLimit("entry_cycles_24h", int64(len(merged)), 3)
			}
			merged[task.CycleID] = now
		}
		for _, key := range keys {
			if e := aiPut(tx, "budgets", key, merged); e != nil {
				return e
			}
		}
		return nil
	})
}
