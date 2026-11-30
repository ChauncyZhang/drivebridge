package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

type targetBindingCrashFixture struct {
	Dir, Domain string
	Scope       RepositoryScope
	Original    Task
	Request     model.AITargetOwnershipRequest
	Proof       model.AITargetOwnership
	Now         time.Time
}

func TestTargetBindingCrashHelper(t *testing.T) {
	mode := os.Getenv("DRIVEBRIDGE_TARGET_BINDING_CRASH_MODE")
	if mode == "" {
		t.Skip("subprocess fault helper")
	}
	raw, err := os.ReadFile(os.Getenv("DRIVEBRIDGE_TARGET_BINDING_CRASH_FIXTURE"))
	require.NoError(t, err)
	var f targetBindingCrashFixture
	require.NoError(t, json.Unmarshal(raw, &f))
	r, err := OpenProtectedRepository(context.Background(), f.Dir, f.Scope, f.Domain, RepositoryOptions{})
	require.NoError(t, err)
	var ctx context.Context = context.Background()
	if mode == "before_commit" {
		ctx = &bindingPublicationContext{Context: ctx, dir: f.Dir, beforePublish: func() { os.Exit(66) }}
	}
	_, err = r.BindTarget(ctx, f.Original.ID, f.Original.Revision, f.Request, f.Proof)
	require.NoError(t, err)
	os.Exit(67)
}
func TestTargetBindingProcessInterruptionRetainsOriginalEvidenceAndUsage(t *testing.T) {
	for _, point := range []string{"before_commit", "after_commit"} {
		t.Run(point, func(t *testing.T) {
			ctx := context.Background()
			original := originalTargetBindingFixture(t, "verifying")
			f := targetBindingCrashFixture{original.repo.dir, original.domain, original.scope, original.task, original.request, original.proof, original.now}
			raw, err := json.Marshal(f)
			require.NoError(t, err)
			file := filepath.Join(filepath.Dir(f.Dir), "binding-crash.json")
			require.NoError(t, os.WriteFile(file, raw, 0600))
			require.NoError(t, original.repo.Close())
			exe, err := os.Executable()
			require.NoError(t, err)
			limited, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(limited, exe, "-test.run=^TestTargetBindingCrashHelper$")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_TARGET_BINDING_CRASH_MODE=" + point, "DRIVEBRIDGE_TARGET_BINDING_CRASH_FIXTURE=" + file}
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.True(t, errors.As(err, &exit), "missing exact crash boundary: %s", out)
			want := 66
			if point == "after_commit" {
				want = 67
			}
			require.Equal(t, want, exit.ExitCode(), "%s", out)
			r, err := OpenProtectedRepository(ctx, f.Dir, f.Scope, f.Domain, RepositoryOptions{})
			require.NoError(t, err)
			defer r.Close()
			current, err := r.Task(ctx, f.Original.ID)
			require.NoError(t, err)
			if point == "before_commit" {
				require.Equal(t, f.Original, current)
			} else {
				require.NotEmpty(t, current.TargetBinding)
			}
			bound, err := r.BindTarget(ctx, f.Original.ID, f.Original.Revision, f.Request, f.Proof)
			require.NoError(t, err)
			require.Equal(t, f.Original.Target, bound.Target)
			require.Equal(t, f.Original.Apply, bound.Apply)
			require.Equal(t, "verifying", bound.State)
			evidence, err := r.Evidence(ctx, bound.ID)
			require.NoError(t, err)
			require.Equal(t, f.Original, evidence.Archived[0])
			files, err := os.ReadDir(filepath.Join(f.Dir, "artifacts"))
			require.NoError(t, err)
			require.Len(t, files, 1, "same original handoff reuses its durable artifact after interruption")
			limits := config.DefaultAISettings().Budgets
			limits.DailyCalls, limits.CycleCalls = 1, 1
			_, err = r.ReserveCall(ctx, "other-cycle", "merge", limits, f.Now)
			var daily *BudgetError
			require.ErrorAs(t, err, &daily)
			require.Equal(t, "daily_calls", daily.Dimension)
			_, err = r.ReserveCall(ctx, bound.CycleID, "merge", limits, f.Now.Add(24*time.Hour))
			var cycle *BudgetError
			require.ErrorAs(t, err, &cycle)
			require.Equal(t, "cycle_calls", cycle.Dimension)
			require.ErrorIs(t, r.ReservePlan(ctx, bound.CycleID, "fourth-plan"), ErrBudget)
			require.ErrorIs(t, r.ReserveEntryCycle(ctx, string(bound.Target.EntryID), "fourth-cycle", f.Now), ErrBudget)
		})
	}
}
