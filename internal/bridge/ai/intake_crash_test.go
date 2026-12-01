package ai

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
)

type intakeExitContext struct {
	context.Context
	checks int
}

func (c *intakeExitContext) Err() error {
	c.checks++
	if c.checks == 10 {
		os.Exit(71)
	} // inside the transaction, after several rows
	return nil
}

// The helper exits without closing Bolt or running Go defers, on either side
// of the intake/cursor commit. It is not itself an acceptance test.
func TestFailureIntakeCrashHelper(t *testing.T) {
	mode := os.Getenv("DRIVEBRIDGE_INTAKE_CRASH_TEST")
	if mode == "" {
		t.Skip("subprocess fault helper")
	}
	r, err := OpenRepository(os.Getenv("DRIVEBRIDGE_INTAKE_CRASH_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	var ctx context.Context = context.Background()
	if mode == "precommit" {
		ctx = &intakeExitContext{Context: ctx}
	}
	if _, err := r.AcceptFailurePage(ctx, scope, intakeFixturePage(scope, 100), 20); err != nil {
		t.Fatal(err)
	}
	task := intakeTask(t, r, "entry-1")
	if _, err := r.ReserveCall(context.Background(), task.CycleID, "merge", config.DefaultAISettings().Budgets, time.Now()); err != nil {
		t.Fatal(err)
	}
	os.Exit(72) // durable intake/cursor + usage, before delivery acknowledgment
}

func TestFailureIntakeProcessCrashHasNoPartialCursorOrBudgetReset(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"precommit", "postcommit"} {
		t.Run(mode, func(t *testing.T) {
			dir := filepath.Join(pipelineDir(t), "child-state")
			child, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(child, exe, "-test.run=^TestFailureIntakeCrashHelper$")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_INTAKE_CRASH_TEST=" + mode, "DRIVEBRIDGE_INTAKE_CRASH_DIR=" + dir}
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			wantExit := 72
			if mode == "precommit" {
				wantExit = 71
			}
			if !errors.As(err, &exit) || exit.ExitCode() != wantExit {
				t.Fatalf("fault helper did not reach %s boundary: %v\n%s", mode, err, output)
			}
			r, err := OpenRepository(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ctx := context.Background()
			scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
			tasks, err := r.Tasks(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cursor, err := r.FailureCursor(ctx, scope)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "precommit" {
				if len(tasks) != 0 || cursor.After != 0 {
					t.Fatalf("partial commit survived crash: %d, %+v", len(tasks), cursor)
				}
			} else if len(tasks) != 100 || cursor.After != 100 || !cursor.Complete {
				t.Fatalf("committed handoff lost: %d, %+v", len(tasks), cursor)
			}
			if _, err := r.AcceptFailurePage(ctx, scope, intakeFixturePage(scope, 100), 20); err != nil {
				t.Fatal(err)
			}
			assertIntakeCounts(t, r, 100, 20, 80)
			if mode == "postcommit" {
				task := intakeTask(t, r, "entry-1")
				limits := config.DefaultAISettings().Budgets
				for i := 1; i < 8; i++ {
					if _, err := r.ReserveCall(ctx, task.CycleID, "merge", limits, time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := r.ReserveCall(ctx, task.CycleID, "merge", limits, time.Now()); !errors.Is(err, ErrBudget) {
					t.Fatal("process crash reset committed usage", err)
				}
			}
		})
	}
}
