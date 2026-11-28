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

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

type evidenceCrashFixture struct {
	Task    Task
	Now     time.Time
	Attempt string
}

type evidenceCrashContext struct {
	context.Context
	root string
}

func (c evidenceCrashContext) Err() error {
	files, _ := os.ReadDir(filepath.Join(c.root, "artifacts"))
	for _, file := range files {
		if len(file.Name()) == 64 {
			os.Exit(73) // immutable artifact published; task handoff not committed
		}
	}
	return nil
}

func TestAIEvidencePruneCrashHelper(t *testing.T) {
	mode := os.Getenv("DRIVEBRIDGE_EVIDENCE_CRASH_TEST")
	if mode == "" {
		t.Skip("subprocess fault helper")
	}
	root := os.Getenv("DRIVEBRIDGE_EVIDENCE_CRASH_DIR")
	r, err := OpenRepository(root)
	require.NoError(t, err)
	ctx := context.Background()
	task := evidenceRetentionTask(t, r)
	task.State = "completed"
	task.Receipt = &model.AIApplyReceipt{RequestID: "original-accepted"}
	task.Capture = &model.AICapture{RemoteSnapshot: model.SnapshotID(uuid.NewString()), Sources: []model.AISource{{Ref: "original", Body: []byte("original full crash-boundary source")}}}
	task.Response = &model.AIResponse{Patches: []model.AIPatch{{Replacement: "original crash-boundary candidate"}}}
	task, err = r.SaveTask(ctx, task)
	require.NoError(t, err)
	now := time.Now().UTC()
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	attempt, err := r.ReserveCall(ctx, task.CycleID, "merge", limits, now)
	require.NoError(t, err)
	for _, plan := range []string{"one", "two", "three"} {
		require.NoError(t, r.ReservePlan(ctx, task.CycleID, plan))
		require.NoError(t, r.ReserveEntryCycle(ctx, string(task.Target.EntryID), plan, now))
	}
	raw, err := json.Marshal(evidenceCrashFixture{Task: task, Now: now, Attempt: attempt})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "fixture.json"), raw, 0600))
	var pruneCtx context.Context = ctx
	if mode == "after_archive" {
		pruneCtx = evidenceCrashContext{Context: ctx, root: root}
	}
	require.NoError(t, r.Prune(pruneCtx, now.Add(8*24*time.Hour)))
	os.Exit(74) // committed task handoff, without Close or Go defers
}

func TestAIEvidenceProcessCrashPreservesHandoffAndOriginalBudgets(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, point := range []string{"after_archive", "after_commit"} {
		t.Run(point, func(t *testing.T) {
			root := filepath.Join(pipelineDir(t), "child-state")
			child, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(child, executable, "-test.run=^TestAIEvidencePruneCrashHelper$")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_EVIDENCE_CRASH_TEST=" + point, "DRIVEBRIDGE_EVIDENCE_CRASH_DIR=" + root}
			output, processErr := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.True(t, errors.As(processErr, &exit), "fault helper did not exit: %v %s", processErr, output)
			want := 73
			if point == "after_commit" {
				want = 74
			}
			require.Equal(t, want, exit.ExitCode(), "wrong crash boundary: %s", output)
			raw, err := os.ReadFile(filepath.Join(root, "fixture.json"))
			require.NoError(t, err)
			var original evidenceCrashFixture
			require.NoError(t, json.Unmarshal(raw, &original))
			r, err := OpenRepository(root)
			require.NoError(t, err)
			defer r.Close()
			ctx := context.Background()
			current, err := r.Task(ctx, original.Task.ID)
			require.NoError(t, err)
			if point == "after_archive" {
				require.Equal(t, original.Task, current, "uncommitted task cannot lose source bodies")
			} else {
				require.Nil(t, current.Capture)
				require.NotEmpty(t, current.EvidenceArchive)
			}
			filesBefore, err := os.ReadDir(filepath.Join(root, "artifacts"))
			require.NoError(t, err)
			require.Len(t, filesBefore, 1)
			require.NoError(t, r.Prune(ctx, original.Now.Add(8*24*time.Hour)))
			evidence, err := r.Evidence(ctx, original.Task.ID)
			require.NoError(t, err)
			require.Len(t, evidence.Archived, 1)
			require.Equal(t, original.Task, evidence.Archived[0])
			require.Equal(t, original.Task.CycleID, evidence.Current.CycleID)
			require.Equal(t, original.Task.State, evidence.Current.State)
			require.NoError(t, r.Prune(ctx, original.Now.Add(9*24*time.Hour)))
			filesAfter, err := os.ReadDir(filepath.Join(root, "artifacts"))
			require.NoError(t, err)
			require.Len(t, filesAfter, 1, "restart must reuse the actual verified original artifact")
			limits := config.DefaultAISettings().Budgets
			limits.DailyCalls, limits.CycleCalls = 1, 1
			_, err = r.ReserveCall(ctx, "different-cycle", "merge", limits, original.Now.Add(time.Second))
			var daily *BudgetError
			require.ErrorAs(t, err, &daily)
			require.Equal(t, "daily_calls", daily.Dimension)
			_, err = r.ReserveCall(ctx, original.Task.CycleID, "merge", limits, original.Now.Add(24*time.Hour+time.Second))
			var cycle *BudgetError
			require.ErrorAs(t, err, &cycle)
			require.Equal(t, "cycle_calls", cycle.Dimension)
			require.ErrorIs(t, r.ReservePlan(ctx, original.Task.CycleID, "four"), ErrBudget)
			require.ErrorIs(t, r.ReserveEntryCycle(ctx, string(original.Task.Target.EntryID), "four", original.Now.Add(time.Second)), ErrBudget)
			call, stop, err := r.CallContext(ctx, original.Attempt)
			if err == nil {
				deadline, ok := call.Deadline()
				require.True(t, ok)
				require.WithinDuration(t, original.Now.Add(90*time.Second), deadline, time.Second)
				stop()
			} else {
				require.ErrorIs(t, err, ErrBudget, "unfinished attempt must persist even if its original deadline elapsed")
			}
		})
	}
}
