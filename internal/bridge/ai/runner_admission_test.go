package ai

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestRunnerPassivePromotionCompetesWithConcurrentEnqueue(t *testing.T) {
	for _, state := range []string{"waiting_worker", "verifying", "verifying_recovery"} {
		t.Run(state, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			repo, err := OpenRepository(pipelineDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			target := model.AITarget{MountID: "mount", EntryID: "original"}
			task, err := repo.EnqueueWithLimit(ctx, target, "original_failure", "original_input", 1)
			if err != nil {
				t.Fatal(err)
			}
			task.State = state
			resume := "executing_recovery"
			switch state {
			case "waiting_worker":
				resume, task.ResumeState = "diagnosing", "diagnosing"
			case "verifying":
				resume = "executing"
				task.Apply = &model.AIApplyRequest{RequestID: uuid.NewString()}
			case "verifying_recovery":
				task.Recovery = &model.AIRecoveryRequest{ActionID: uuid.NewString()}
			}
			task, err = repo.SaveTask(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			entered := make(chan struct{})
			advance := make(chan struct{})
			runner := &Runner{Repository: repo, WithQueueAdmission: func(ctx context.Context, _ Task, _ bool, fn func(context.Context, int) error) error {
				return fn(ctx, 1)
			}, Process: func(ctx context.Context, current Task) (Task, error) {
				close(entered)
				select {
				case <-advance:
					current.State, current.ResumeState = resume, ""
					return current, nil
				case <-ctx.Done():
					return current, ctx.Err()
				}
			}}
			finished := make(chan error, 1)
			go func() { finished <- runner.Tick(ctx) }()
			defer func() {
				cancel()
				if finished != nil {
					<-finished
				}
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// Simulate an IPC enqueue filling the slot after the runner
			// started observing the original task.
			other, err := repo.EnqueueWithLimit(ctx, model.AITarget{MountID: "mount", EntryID: "new"}, "failure", "input", 1)
			if err != nil {
				t.Fatal(err)
			}
			close(advance)
			err = <-finished
			finished = nil
			if err != nil {
				t.Fatal(err)
			}
			got, err := repo.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != state || got.ResumeState != task.ResumeState || got.CycleID != task.CycleID || hashJSON(got.Apply) != hashJSON(task.Apply) || hashJSON(got.Recovery) != hashJSON(task.Recovery) || !got.NextAt.After(time.Now()) {
				t.Fatalf("full queue changed original passive intent: state=%s resume=%s retry=%v", got.State, got.ResumeState, got.NextAt)
			}
			if _, err := repo.Cancel(ctx, other.ID); err != nil {
				t.Fatal(err)
			}
			// Make the deferred observation due without sleeping.
			got.NextAt = time.Now().Add(-time.Second)
			if _, err = repo.SaveTask(ctx, got); err != nil {
				t.Fatal(err)
			}
			runner.Process = func(_ context.Context, current Task) (Task, error) {
				current.State, current.ResumeState = resume, ""
				return current, nil
			}
			if err = runner.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			got, err = repo.Task(ctx, task.ID)
			if err != nil || got.State != resume || got.CycleID != task.CycleID {
				t.Fatalf("the original task could not take the released slot: %+v, %v", got, err)
			}
		})
	}
}
