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
	// WithQueueAdmission supplies current capacity and holds settings admission
	// through publication. exclusive requests the draft/bundle publication fence.
	WithQueueAdmission func(ctx context.Context, task Task, exclusive bool, publish func(context.Context, int) error) error
	// VerifyCaptureReferences checks new Store references using the same
	// worker instance that was observed before processing the phase.
	VerifyCaptureReferences func(context.Context, model.AICaptureReferences) error
	// AfterCommit receives the exact published state outside queue admission.
	AfterCommit func(context.Context, Task)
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
	if r.BindQueueObservation != nil && (!activeAdmission(task) || r.VerifyCaptureReferences != nil) {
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
	committed, saveErr := r.saveProgress(publicationCtx, task, next)
	if errors.Is(saveErr, ErrTaskChanged) {
		return nil
	}
	if saveErr != nil {
		return saveErr
	}
	if err == nil && committed.ID != "" && r.AfterCommit != nil {
		r.AfterCommit(ctx, committed)
	}
	return nil
}

func (r *Runner) saveProgress(ctx context.Context, before, next Task) (committed Task, err error) {
	var request model.AICaptureReferences
	verify := false
	if r.VerifyCaptureReferences != nil && next.Capture != nil {
		request = model.AICaptureReferences{Expected: next.Capture.Expected, SnapshotID: next.Capture.RemoteSnapshot}
		verify = (request.SnapshotID != "" || request.HasArtifacts()) &&
			(before.Capture == nil || before.Capture.RemoteSnapshot != request.SnapshotID || before.Capture.Expected != request.Expected)
	}
	exclusive := verify && request.HasArtifacts()
	publish := func(ctx context.Context, limit int) error {
		if verify && limit != 0 {
			owned, release, err := r.Repository.admitHistoryReferences(ctx, !exclusive)
			if err != nil {
				return err
			}
			defer release()
			ctx = owned
			if err = r.VerifyCaptureReferences(owned, request); err != nil {
				// Keep the original phase and any issued receipt. Its next tick
				// will obtain fresh evidence before planning or sending again.
				next = before
				next.LastError = "capture_snapshot_unavailable"
				if exclusive {
					next.LastError = "capture_references_unavailable"
				}
				next.NextAt = time.Now().Add(10 * time.Second)
			}
		}
		var err error
		committed, err = r.Repository.saveTask(ctx, next, limit)
		return err
	}
	if r.WithQueueAdmission == nil || activeAdmission(before) || !activeAdmission(next) {
		err = publish(ctx, config.DefaultAISettings().Budgets.QueueSize)
		return
	}
	err = r.WithQueueAdmission(ctx, next, exclusive, publish)
	return
}
