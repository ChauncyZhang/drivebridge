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
	// WithQueueLimit supplies the current capacity and holds settings
	// admission only while a passive task claims a slot.
	WithQueueLimit func(context.Context, func(int) error) error
	mu             sync.Mutex
	activeID       string
	cancel         context.CancelFunc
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
		if err := r.Tick(ctx); err != nil && ctx.Err() != nil {
			return nil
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
		if terminal(task.State) || task.NextAt.After(time.Now()) {
			continue
		}
		callCtx, cancel := context.WithCancel(ctx)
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
		saveErr := r.saveProgress(ctx, task, next)
		if errors.Is(saveErr, ErrTaskChanged) {
			return nil
		}
		if saveErr != nil {
			return saveErr
		}
		return nil
	}
	return nil
}

func (r *Runner) saveProgress(ctx context.Context, before, next Task) error {
	if r.WithQueueLimit == nil || activeAdmission(before) || !activeAdmission(next) {
		_, err := r.Repository.SaveTask(ctx, next)
		return err
	}
	ctx, release, err := r.Repository.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	return r.WithQueueLimit(ctx, func(limit int) error {
		_, err := r.Repository.saveTask(ctx, next, limit)
		return err
	})
}
