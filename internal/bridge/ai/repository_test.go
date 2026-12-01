package ai

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIRunnerSingleWriterAndRestart(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := OpenRepository(dir); err == nil {
		other.Close()
		t.Fatal("second writer opened AI repository")
	}
	target := model.AITarget{MountID: "mount", EntryID: "entry", DiagnosticCycle: "cycle"}
	a, err := r.Enqueue(context.Background(), target, "failure", "input")
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Enqueue(context.Background(), target, "failure", "input")
	if err != nil || a.ID != b.ID {
		t.Fatalf("duplicate tasks: %+v %v", b, err)
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	tasks, err := r.Tasks(context.Background())
	if err != nil || len(tasks) != 1 || tasks[0].ID != a.ID {
		t.Fatalf("lost queue after restart: %+v %v", tasks, err)
	}
}

func TestAIBudgetCannotResetWithTaskID(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	limits := config.DefaultAISettings().Budgets
	limits.CycleCalls = 2
	limits.DailyCalls = 3
	now := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		if _, err = r.ReserveCall(context.Background(), "original-cycle", "merge", limits, now); err != nil {
			t.Fatal(err)
		}
	}
	r.Close()
	r, err = OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err = r.ReserveCall(context.Background(), "original-cycle", "merge", limits, now); !errors.Is(err, ErrBudget) {
		t.Fatalf("restart reset cycle: %v", err)
	}
	if _, err = r.ReserveCall(context.Background(), "other-cycle", "merge", limits, now); err != nil {
		t.Fatal(err)
	}
	if _, err = r.ReserveCall(context.Background(), "third-cycle", "diagnose", limits, now); !errors.Is(err, ErrBudget) {
		t.Fatalf("daily budget bypassed: %v", err)
	}
}

func TestAIBudgetDeadlinePlansAndEntryCyclesPersist(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	limits := config.DefaultAISettings().Budgets
	now := time.Now()
	for _, seconds := range []int{90, 90, 90, 29} {
		id, er := r.ReserveCall(ctx, "cycle", "diagnose", limits, now)
		if er != nil {
			t.Fatal(er)
		}
		if er = r.FinishCall(ctx, id, Usage{}, now.Add(time.Duration(seconds)*time.Second)); er != nil {
			t.Fatal(er)
		}
	}
	id, err := r.ReserveCall(ctx, "cycle", "merge", limits, now)
	if err != nil {
		t.Fatal(err)
	}
	call, stop, err := r.CallContext(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	deadline, ok := call.Deadline()
	if !ok || time.Until(deadline) > 1100*time.Millisecond {
		t.Fatal("activity budget did not bound request deadline", deadline)
	}
	for i := 0; i < 3; i++ {
		if err = r.ReservePlan(ctx, "plans", fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err = r.ReservePlan(ctx, "plans", "fourth"); !errors.Is(err, ErrBudget) {
		t.Fatal("fourth plan accepted", err)
	}
	for i := 0; i < 3; i++ {
		if err = r.ReserveEntryCycle(ctx, "entry", fmt.Sprint(i), now); err != nil {
			t.Fatal(err)
		}
	}
	if err = r.ReserveEntryCycle(ctx, "entry", "fourth", now); !errors.Is(err, ErrBudget) {
		t.Fatal("fourth daily cycle accepted", err)
	}
	if err = r.ReserveEntryCycle(ctx, "entry", "fourth", now.Add(25*time.Hour)); err != nil {
		t.Fatal("expired cycles not released", err)
	}
}
func TestAIErrorSpecificRetryLimits(t *testing.T) {
	p := Pipeline{}
	for _, tc := range []struct {
		code     string
		status   int
		attempts int
	}{{"refused", 0, 1}, {"unsupported_endpoint", 404, 1}, {"invalid_output", 0, 1}, {"transport_error", 0, 2}, {"rate_limited", 429, 2}} {
		task := Task{State: "planning"}
		for i := 0; i < tc.attempts; i++ {
			task, _ = p.modelError(task, &Error{Code: tc.code, HTTPStatus: tc.status})
		}
		if task.State != "stopped" {
			t.Fatal("retry limit not enforced", tc.code, task.State)
		}
	}
}

func TestAIDueIndexDoesNotStarveOverdueReadbackWithNewPlans(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old, err := r.Enqueue(ctx, model.AITarget{EntryID: "old"}, "x", "old")
	if err != nil {
		t.Fatal(err)
	}
	old.State = "verifying"
	old.Apply = &model.AIApplyRequest{RequestID: "pending"}
	old.NextAt = time.Now().Add(-time.Second)
	old, err = r.SaveTask(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Enqueue(ctx, model.AITarget{EntryID: "new"}, "x", "new"); err != nil {
		t.Fatal(err)
	}
	due, err := r.DueTasks(ctx, time.Now(), 1)
	if err != nil || len(due) != 1 || due[0].ID != old.ID {
		t.Fatal("overdue readback was starved by zero-time new plans", err)
	}
}
