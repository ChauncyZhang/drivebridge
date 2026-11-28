package ai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type oldRepositoryFixture struct {
	Tasks             []Task
	Now               time.Time
	Attempt, Artifact string
}

func oldRepositoryBinary(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("DRIVEBRIDGE_TEST_OLD_AI_BINARY")
	if binary == "" {
		t.Skip("exact old AI producer binary required for compatibility acceptance")
	}
	return binary
}
func oldRepositoryCommand(t *testing.T, binary, dir, mode string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestCodexOldAIRepositoryFixture$")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_TEST_OLD_AI_MODE=" + mode, "DRIVEBRIDGE_TEST_OLD_AI_DIR=" + dir}
	return cmd
}
func produceOldRepository(t *testing.T, dir string) oldRepositoryFixture {
	t.Helper()
	cmd := oldRepositoryCommand(t, oldRepositoryBinary(t), dir, "produce")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "old producer: %s", out)
	raw, err := os.ReadFile(filepath.Join(dir, "old-ai-fixture.json"))
	require.NoError(t, err)
	var f oldRepositoryFixture
	require.NoError(t, json.Unmarshal(raw, &f))
	require.Len(t, f.Tasks, 4)
	return f
}
func copyRepositoryFixture(t *testing.T, source, destination string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(source, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0600)
	}))
}
func TestProtectedAIRepositoryUpgradesActualOldDataWithStandaloneBackup(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "old-ai")
	f := produceOldRepository(t, dir)
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(ctx, dir, scope, filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	for _, task := range f.Tasks {
		got, err := r.Task(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, task, got, "preserve original target/state/cancel/unknown request, never autoqueue")
	}
	_, err = r.Artifact(ctx, f.Artifact)
	require.NoError(t, err)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, "different-cycle", "merge", limits, f.Now)
	var daily *BudgetError
	require.ErrorAs(t, err, &daily)
	require.Equal(t, "daily_calls", daily.Dimension)
	_, err = r.ReserveCall(ctx, f.Tasks[0].CycleID, "merge", limits, f.Now.Add(24*time.Hour))
	var cycle *BudgetError
	require.ErrorAs(t, err, &cycle)
	require.Equal(t, "cycle_calls", cycle.Dimension)
	require.ErrorIs(t, r.ReservePlan(ctx, f.Tasks[0].CycleID, "fourth"), ErrBudget)
	require.ErrorIs(t, r.ReserveEntryCycle(ctx, string(f.Tasks[0].Target.EntryID), "fourth", f.Now), ErrBudget)
	// Unknown old account bindings remain readable, never runnable as a new
	// account. Actual adoption is a separate original-owner reconciliation.
	due, err := r.DueTasks(ctx, f.Now.Add(time.Hour), 100)
	require.NoError(t, err)
	require.Empty(t, due)
	backup := filepath.Dir(filepath.Join(dir, filepath.FromSlash(r.protection.upgrade.Manifest)))
	standalone := filepath.Join(root, "standalone-recovery")
	copyRepositoryFixture(t, backup, standalone)
	require.NoError(t, r.Close())
	old := oldRepositoryCommand(t, oldRepositoryBinary(t), dir, "inspect")
	out, err := old.CombinedOutput()
	var exit *exec.ExitError
	require.True(t, errors.As(err, &exit), "old unexpectedly opened upgraded repository: %s", out)
	require.Equal(t, 79, exit.ExitCode())
	require.Contains(t, string(out), "unsupported AI repository schema")
	require.NoError(t, os.Rename(dir, dir+"-unavailable"))
	recovery, err := OpenRepository(standalone)
	require.NoError(t, err)
	defer recovery.Close()
	for _, task := range f.Tasks {
		got, err := recovery.Task(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, task, got)
	}
	_, err = recovery.Artifact(ctx, f.Artifact)
	require.NoError(t, err)
}
func TestProtectedAIRepositoryCannotUpgradeActualLiveOldWriter(t *testing.T) {
	binary := oldRepositoryBinary(t)
	root := pipelineDir(t)
	dir := filepath.Join(root, "old-live")
	old := oldRepositoryCommand(t, binary, dir, "hold")
	input, err := old.StdinPipe()
	require.NoError(t, err)
	output, err := old.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, old.Start())
	defer func() { _ = input.Close(); _ = old.Process.Kill(); _ = old.Wait() }()
	reader := bufio.NewReader(output)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "OLD_AI_READY", strings.TrimSpace(line))
	r, err := OpenProtectedRepository(context.Background(), dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{})
	if r != nil {
		r.Close()
	}
	require.ErrorIs(t, err, bolt.ErrTimeout)
	_, err = os.Stat(filepath.Join(dir, "upgrades"))
	require.True(t, os.IsNotExist(err), "no backup or floor write without original writer ownership")
	_, err = io.WriteString(input, "write\n")
	require.NoError(t, err)
	line, err = reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "OLD_AI_WROTE", strings.TrimSpace(line))
	_, err = io.WriteString(input, "close\n")
	require.NoError(t, err)
	require.NoError(t, old.Wait())
	next, err := OpenProtectedRepository(context.Background(), dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	defer next.Close()
	tasks, err := next.Tasks(context.Background())
	require.NoError(t, err)
	require.Len(t, tasks, 5, "snapshot must include original commit after refused upgrade")
}
