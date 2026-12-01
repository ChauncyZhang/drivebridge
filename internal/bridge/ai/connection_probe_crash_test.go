package ai

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

type connectionProbeCrashCase struct {
	Dir, Domain, Source string
	Scope               RepositoryScope
	Settings            config.AISettings
}
type connectionProbeExitContext struct {
	context.Context
	dir string
}

func (c connectionProbeExitContext) Err() error {
	paths, _ := filepath.Glob(filepath.Join(c.dir, "artifacts", "*"))
	for _, path := range paths {
		if len(filepath.Base(path)) == 64 {
			os.Exit(83)
		}
	}
	return c.Context.Err()
}
func TestConnectionProbeCrashHelper(t *testing.T) {
	mode := os.Getenv("DRIVEBRIDGE_CONNECTION_PROBE_CRASH")
	if mode == "" {
		t.Skip("connection probe process helper")
	}
	raw, err := os.ReadFile(os.Getenv("DRIVEBRIDGE_CONNECTION_PROBE_CASE"))
	require.NoError(t, err)
	var f connectionProbeCrashCase
	require.NoError(t, json.Unmarshal(raw, &f))
	r, err := OpenProtectedRepository(context.Background(), f.Dir, f.Scope, f.Domain, RepositoryOptions{ExpectedSource: f.Source})
	require.NoError(t, err)
	var ctx context.Context = context.Background()
	if mode == "after_archive" {
		ctx = connectionProbeExitContext{Context: ctx, dir: f.Dir}
	}
	task, err := r.EnqueueConnectionProbe(ctx, f.Scope.ConfigID, f.Settings)
	require.NoError(t, err)
	ok, err := r.IsConnectionProbe(context.Background(), task)
	require.NoError(t, err)
	require.True(t, ok)
	os.Exit(84)
}

func TestConnectionProbeProcessInterruptionRetainsOriginalTaskAndAllowance(t *testing.T) {
	for _, phase := range []string{"after_archive", "after_owner"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
			old, err := OpenRepository(dir)
			require.NoError(t, err)
			first, err := old.Enqueue(ctx, model.AITarget{DiagnosticCycle: "probe:1"}, "probe", "1")
			require.NoError(t, err)
			second, err := old.Enqueue(ctx, model.AITarget{DiagnosticCycle: "probe:2"}, "probe", "2")
			require.NoError(t, err)
			s := config.DefaultAISettings()
			s.Mode = "diagnose"
			s.Budgets.CycleCalls = 2
			now := time.Now().UTC()
			for _, task := range []Task{first, second} {
				id, err := old.ReserveCall(ctx, task.CycleID, "diagnose", s.Budgets, now)
				require.NoError(t, err)
				require.NoError(t, old.FinishCall(ctx, id, Usage{}, now))
			}
			require.NoError(t, old.Close())
			scope := repositoryProtectionScope()
			scope.Accounts = nil
			r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			header, err := r.ProtectionIdentity(ctx)
			require.NoError(t, err)
			require.NoError(t, r.Close())
			f := connectionProbeCrashCase{dir, domain, header.Source, scope, s}
			raw, err := json.Marshal(f)
			require.NoError(t, err)
			file := filepath.Join(root, "crash.json")
			require.NoError(t, os.WriteFile(file, raw, 0600))
			exe, err := os.Executable()
			require.NoError(t, err)
			child, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(child, exe, "-test.run=^TestConnectionProbeCrashHelper$")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_CONNECTION_PROBE_CRASH=" + phase, "DRIVEBRIDGE_CONNECTION_PROBE_CASE=" + file}
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.True(t, errors.As(err, &exit), "missing process boundary: %s", out)
			want := 84
			if phase == "after_archive" {
				want = 83
			}
			require.Equal(t, want, exit.ExitCode(), "wrong process boundary: %s", out)
			r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: header.Source})
			require.NoError(t, err)
			defer r.Close()
			task, err := r.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
			require.NoError(t, err)
			require.Equal(t, second.ID, task.ID)
			require.Equal(t, second.CycleID, task.CycleID)
			require.Equal(t, second.Target, task.Target)
			tasks, err := r.Tasks(ctx)
			require.NoError(t, err)
			require.Len(t, tasks, 2)
			_, err = r.reserveConnectionProbeCall(ctx, task, "diagnose", s.Budgets, now)
			var limit *BudgetError
			require.ErrorAs(t, err, &limit)
			require.Equal(t, "cycle_calls", limit.Dimension)
			require.Equal(t, int64(2), limit.Used)
			_, err = r.Evidence(ctx, task.ID)
			require.NoError(t, err)
		})
	}
}
