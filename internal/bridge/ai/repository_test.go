package ai

import (
	"context"
	"errors"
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
