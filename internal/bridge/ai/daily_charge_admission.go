package ai

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type CoordinatedBudgetRequest struct {
	At             time.Time
	Cycles         []string
	Entries        []string
	Adopt          bool
	SeparateCycles bool
}

type CoordinatedCycleBudgetUsage struct {
	Calls         int
	LearningCalls int
	Active        time.Duration
}

type CoordinatedBudgetUsage struct {
	DailyCalls    int
	CycleCalls    int
	LearningCalls int
	CycleActive   time.Duration
	CyclePlans    []string
	EntryCycles   map[string]time.Time
	ByCycle       map[string]CoordinatedCycleBudgetUsage
	coordinated   bool
}

// BudgetAdmission holds the installation's reservation gate through the
// original repository transaction and its independent admission witness.
type BudgetAdmission func(context.Context, CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error)

func (r *Repository) WithBudgetAdmission(admission BudgetAdmission) *Repository {
	copy := *r
	copy.budgetAdmission = admission
	return &copy
}

func coordinatedBudgetRequest(now time.Time, adopt bool, cycles ...string) CoordinatedBudgetRequest {
	req := CoordinatedBudgetRequest{At: now, Adopt: adopt}
	seen := make(map[string]bool, len(cycles))
	for _, id := range cycles {
		if id != "" && !seen[id] {
			req.Cycles = append(req.Cycles, id)
			seen[id] = true
		}
	}
	return req
}

func (r *Repository) updateWithBudgetAdmission(ctx context.Context, now time.Time, cycles []string, reservation *string, mutate func(*bolt.Tx, CoordinatedBudgetUsage) error) error {
	apply := func(tx *bolt.Tx, usage CoordinatedBudgetUsage) error {
		if evaluation, ok := ctx.Value(evaluationChargeKey{}).(evaluationChargeTask); ok && reservation != nil {
			if err := r.checkEvaluationModelAdmissionTx(tx, evaluation, time.Now().UTC()); err != nil {
				return err
			}
			if err := mutate(tx, usage); err != nil || *reservation == "" {
				return err
			}
			return bindEvaluationAttemptTx(tx, *reservation, evaluation)
		}
		return mutate(tx, usage)
	}
	if r.budgetAdmission == nil {
		if r.protection != nil && r.protection.chargeFence != nil && reservation != nil {
			return ErrRepositoryProtectionRequired
		}
		return r.update(ctx, func(tx *bolt.Tx) error { return apply(tx, CoordinatedBudgetUsage{}) })
	}
	return r.withBudgetAdmission(ctx, coordinatedBudgetRequest(now, reservation != nil, cycles...), func(ctx context.Context, external CoordinatedBudgetUsage, seal func(context.Context, string) error) error {
		key := "day:" + now.UTC().Format(time.DateOnly)
		if time.Now().UTC().Format(time.DateOnly) != now.UTC().Format(time.DateOnly) {
			return model.ErrVersionChanged
		}
		charged := false
		err := r.update(ctx, func(tx *bolt.Tx) error {
			count := func() (int, error) {
				row := tx.Bucket([]byte("budgets")).Get([]byte(key))
				if row == nil {
					return 0, nil
				}
				return decodeDailyCalls(row)
			}
			before, err := count()
			if err != nil {
				return err
			}
			if err := apply(tx, external); err != nil {
				return err
			}
			after, err := count()
			if err != nil {
				return err
			}
			if after < before || after-before > 1 {
				return ErrEvidenceIntegrity
			}
			charged = after > before
			if charged && (reservation == nil || !repositoryUUID(*reservation)) {
				return ErrEvidenceIntegrity
			}
			if time.Now().UTC().Format(time.DateOnly) != now.UTC().Format(time.DateOnly) {
				return model.ErrVersionChanged
			}
			return nil
		})
		if err != nil || !charged {
			return err
		}
		// The original transaction is charged once. The independent roster
		// fence must reach durable storage before sending to the model.
		if err := seal(ctx, *reservation); err != nil {
			return err
		}
		if time.Now().UTC().Format(time.DateOnly) != now.UTC().Format(time.DateOnly) {
			return model.ErrVersionChanged
		}
		return nil
	})
}

func (r *Repository) withBudgetAdmission(ctx context.Context, req CoordinatedBudgetRequest, run func(context.Context, CoordinatedBudgetUsage, func(context.Context, string) error) error) error {
	if r.budgetAdmission == nil {
		return run(ctx, CoordinatedBudgetUsage{}, nil)
	}
	ctx, release, err := r.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	external, seal, done, err := r.budgetAdmission(ctx, req)
	if err != nil {
		return err
	}
	if done == nil {
		return ErrEvidenceIntegrity
	}
	defer done()
	if req.Adopt && seal == nil {
		return ErrEvidenceIntegrity
	}
	if req.SeparateCycles {
		if len(external.ByCycle) != len(req.Cycles) {
			return ErrEvidenceIntegrity
		}
		for _, id := range req.Cycles {
			if _, ok := external.ByCycle[id]; !ok {
				return ErrEvidenceIntegrity
			}
		}
	}
	external.coordinated = len(req.Cycles) > 0
	return run(ctx, external, seal)
}
