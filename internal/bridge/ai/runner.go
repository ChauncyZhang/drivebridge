package ai

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Processor advances one durable phase. The runner serializes model work while
// its IPC host remains responsive to cancellation and status requests.
type Processor func(context.Context, Task) (Task, error)
type Runner struct {
	Repository   *Repository
	Process      Processor
	PollInterval time.Duration
	// BindQueueObservation carries a worker observation from a passive
	// processing phase through any later active queue publication.
	BindQueueObservation func(context.Context, Task) context.Context
	// WithQueueAdmission supplies the current capacity, or zero to deny a
	// transition, while holding settings admission through publication.
	WithQueueAdmission func(context.Context, Task, func(context.Context, int) error) error
	// AlternateTick advances an original retained repository on this same
	// scheduler, so two repositories never run model phases concurrently.
	AlternateTick      func(context.Context)
	mu                 sync.Mutex
	StopBeforeNextTick func() bool

	activeID string
	cancel   context.CancelFunc
}

func (r *Runner) Cancel(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeID == id && r.cancel != nil {
		r.cancel()
	}
}
func (r *Runner) Run(ctx context.Context) error {
	interval := r.PollInterval
	if interval <= 0 {
		interval = time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if r.StopBeforeNextTick != nil && r.StopBeforeNextTick() {
			return nil
		}
		if err := r.Tick(ctx); err != nil && ctx.Err() != nil {
			return nil
		}
		if r.AlternateTick != nil && ctx.Err() == nil && (r.StopBeforeNextTick == nil || !r.StopBeforeNextTick()) {
			r.AlternateTick(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
func (r *Runner) Tick(ctx context.Context) error {
	if r.Process == nil {
		return nil
	}
	tasks, err := r.Repository.DueTasks(ctx, time.Now(), 1)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		return r.TickTask(ctx, task)
	}
	return nil
}

// TickTask advances a task selected by a caller's stronger ownership check.
func (r *Runner) TickTask(ctx context.Context, task Task) error {
	if r.Process == nil || terminal(task.State) || task.NextAt.After(time.Now()) {
		return nil
	}
	publicationCtx := ctx
	if r.BindQueueObservation != nil && !activeAdmission(task) {
		publicationCtx = r.BindQueueObservation(ctx, task)
	}
	callCtx, cancel := context.WithCancel(publicationCtx)
	r.mu.Lock()
	r.activeID = task.ID
	r.cancel = cancel
	r.mu.Unlock()
	next, err := r.Process(callCtx, task)
	cancel()
	r.mu.Lock()
	r.activeID = ""
	r.cancel = nil
	r.mu.Unlock()
	if err != nil {
		next = task
		var api *Error
		if errors.As(err, &api) {
			next.LastError = api.Code
			next.NextAt = time.Now().Add(api.RetryAfter)
		} else {
			next.LastError = "worker_unavailable"
		}
		if !next.NextAt.After(time.Now()) {
			next.NextAt = time.Now().Add(10 * time.Second)
		}
	}
	saveErr := r.saveProgress(publicationCtx, task, next)
	if errors.Is(saveErr, ErrTaskChanged) {
		return nil
	}
	if saveErr != nil {
		return saveErr
	}
	return nil
}

func (r *Runner) saveProgress(ctx context.Context, before, next Task) error {
	if r.WithQueueAdmission == nil || activeAdmission(before) || !activeAdmission(next) {
		_, err := r.Repository.SaveTask(ctx, next)
		return err
	}
	return r.WithQueueAdmission(ctx, next, func(ctx context.Context, limit int) error {
		_, err := r.Repository.saveTask(ctx, next, limit)
		return err
	})
}
