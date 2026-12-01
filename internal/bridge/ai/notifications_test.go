package ai

import (
	"context"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAINotificationAggregatesCycle(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	first, err := r.ClaimNotification(context.Background(), "cycle", "permission_denied")
	if err != nil || !first {
		t.Fatal(first, err)
	}
	second, err := r.ClaimNotification(context.Background(), "cycle", "permission_denied")
	if err != nil || second {
		t.Fatal(second, err)
	}
}

func TestRunnerNotificationHookReceivesOnlyCommittedProgress(t *testing.T) {
	for _, scenario := range []string{"committed", "canceled_while_processing"} {
		t.Run(scenario, func(t *testing.T) {
			r, err := OpenRepository(pipelineDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ctx := context.Background()
			before, err := r.Enqueue(ctx, model.AITarget{MountID: "mount"}, "test", "input")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			runner := Runner{Repository: r, Process: func(ctx context.Context, task Task) (Task, error) {
				if scenario == "canceled_while_processing" {
					if _, err := r.Cancel(ctx, task.ID); err != nil {
						t.Fatal(err)
					}
				}
				task.State, task.LastError = "stopped", "credential_unavailable"
				return task, nil
			}, AfterCommit: func(ctx context.Context, task Task) {
				calls++
				current, err := r.Task(ctx, task.ID)
				if err != nil || task.Revision != before.Revision+1 || current.Revision != task.Revision || current.State != "stopped" || current.LastError != task.LastError {
					t.Fatal("notification hook ran without the committed task", current, err)
				}
			}}
			if err := runner.TickTask(ctx, before); err != nil {
				t.Fatal(err)
			}
			if (calls == 1) != (scenario == "committed") {
				t.Fatal("unexpected notification hook calls", calls)
			}
		})
	}
}
