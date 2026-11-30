package ai

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

// Processor advances one durable phase. The runner serializes model work while
// its IPC host remains responsive to cancellation and status requests.
type Processor func(context.Context, Task) (Task, error)
type Runner struct {
	Repository   *Repository
	Process      Processor
	PollInterval time.Duration
	// BindQueueObservation carries the original worker through queue and
	// snapshot publication checks.
	BindQueueObservation func(context.Context, Task) context.Context
	// WithQueueAdmission supplies the current capacity, or zero to deny a
	// transition, while holding settings admission through publication.
	WithQueueAdmission func(context.Context, Task, func(context.Context, int) error) error
	// VerifyCaptureSnapshot checks a new Store reference using the same
	// worker instance that was observed before processing the phase.
	VerifyCaptureSnapshot func(context.Context, model.AICaptureSnapshot) error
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
	if r.BindQueueObservation != nil && (!activeAdmission(task) || r.VerifyCaptureSnapshot != nil) {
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
	publish := func(ctx context.Context, limit int) error {
		if r.VerifyCaptureSnapshot != nil && next.Capture != nil && next.Capture.RemoteSnapshot != "" && limit != 0 &&
			(before.Capture == nil || before.Capture.RemoteSnapshot != next.Capture.RemoteSnapshot || before.Capture.Expected != next.Capture.Expected) {
			owned, release, err := r.Repository.AdmitHistoryReferences(ctx)
			if err != nil {
				return err
			}
			defer release()
			ctx = owned
			request := model.AICaptureSnapshot{Expected: next.Capture.Expected, SnapshotID: next.Capture.RemoteSnapshot}
			if err = r.VerifyCaptureSnapshot(owned, request); err != nil {
				// Keep the original phase and any issued receipt. Its next tick
				// will obtain fresh evidence before planning or sending again.
				next = before
				next.LastError = "capture_snapshot_unavailable"
				next.NextAt = time.Now().Add(10 * time.Second)
			}
		}
		_, err := r.Repository.saveTask(ctx, next, limit)
		return err
	}
	if r.WithQueueAdmission == nil || activeAdmission(before) || !activeAdmission(next) {
		return publish(ctx, config.DefaultAISettings().Budgets.QueueSize)
	}
	return r.WithQueueAdmission(ctx, next, publish)
}
