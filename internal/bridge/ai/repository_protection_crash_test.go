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
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

type repositoryUpgradeFixture struct {
	Dir, Domain string
	Scope       RepositoryScope
}
type repositoryUpgradeExitContext struct {
	context.Context
	dir string
}

func (c repositoryUpgradeExitContext) Err() error {
	paths, _ := filepath.Glob(filepath.Join(c.dir, "upgrades", "protection-*", "manifest.json"))
	if len(paths) > 0 {
		os.Exit(75)
	} // completed durable recovery point, before floor commit
	return nil
}
func TestProtectedAIRepositoryUpgradeCrashHelper(t *testing.T) {
	mode := os.Getenv("DRIVEBRIDGE_AI3_CRASH_MODE")
	if mode == "" {
		t.Skip("subprocess fault helper")
	}
	raw, err := os.ReadFile(os.Getenv("DRIVEBRIDGE_AI3_CRASH_FIXTURE"))
	require.NoError(t, err)
	var f repositoryUpgradeFixture
	require.NoError(t, json.Unmarshal(raw, &f))
	var ctx context.Context = context.Background()
	if mode == "after_backup" {
		ctx = repositoryUpgradeExitContext{Context: ctx, dir: f.Dir}
	}
	r, err := OpenProtectedRepository(ctx, f.Dir, f.Scope, f.Domain, RepositoryOptions{})
	require.NoError(t, err)
	_, err = r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	os.Exit(76) // floor/scope/source/instance all committed, no Close or defers
}
func TestProtectedAIRepositoryProcessInterruptionKeepsOriginalAndVerifiedBackup(t *testing.T) {
	for _, point := range []string{"after_backup", "after_commit"} {
		t.Run(point, func(t *testing.T) {
			root := pipelineDir(t)
			dir := filepath.Join(root, "ai")
			original := produceOldRepository(t, dir)
			f := repositoryUpgradeFixture{Dir: dir, Domain: filepath.Join(root, "domain"), Scope: repositoryProtectionScope()}
			raw, err := json.Marshal(f)
			require.NoError(t, err)
			fixture := filepath.Join(root, "fixture.json")
			require.NoError(t, os.WriteFile(fixture, raw, 0600))
			exe, err := os.Executable()
			require.NoError(t, err)
			child, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(child, exe, "-test.run=^TestProtectedAIRepositoryUpgradeCrashHelper$")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_AI3_CRASH_MODE=" + point, "DRIVEBRIDGE_AI3_CRASH_FIXTURE=" + fixture}
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			require.True(t, errors.As(err, &exit), "fault boundary missing: %s", out)
			want := 75
			if point == "after_commit" {
				want = 76
			}
			require.Equal(t, want, exit.ExitCode(), "wrong original transaction boundary: %s", out)
			paths, err := filepath.Glob(filepath.Join(dir, "upgrades", "protection-*", "manifest.json"))
			require.NoError(t, err)
			require.Len(t, paths, 1)
			firstBackup, err := os.ReadFile(paths[0])
			require.NoError(t, err)
			var later Task
			if point == "after_backup" {
				old := oldRepositoryCommand(t, oldRepositoryBinary(t), dir, "inspect")
				out, err := old.CombinedOutput()
				require.NoError(t, err, "original old reader still accepts pre-floor DB: %s", out)
				// A supported legacy writer can still commit before the retry. The
				// retry must copy that newer state, not trust its old finished backup.
				legacy, err := OpenRepository(dir)
				require.NoError(t, err)
				later, err = legacy.Enqueue(context.Background(), model.AITarget{MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}, "after-interruption", "later-input")
				require.NoError(t, err)
				require.NoError(t, legacy.Close())
			}
			r, err := OpenProtectedRepository(context.Background(), dir, f.Scope, f.Domain, RepositoryOptions{})
			require.NoError(t, err)
			defer r.Close()
			for _, before := range original.Tasks {
				after, err := r.Task(context.Background(), before.ID)
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
			count := 1
			if point == "after_backup" {
				count = 2
				got, err := r.Task(context.Background(), later.ID)
				require.NoError(t, err)
				require.Equal(t, later, got)
			}
			pathsAfter, err := filepath.Glob(filepath.Join(dir, "upgrades", "protection-*", "manifest.json"))
			require.NoError(t, err)
			require.Len(t, pathsAfter, count)
			unchanged, err := os.ReadFile(paths[0])
			require.NoError(t, err)
			require.Equal(t, firstBackup, unchanged, "never overwrite earlier complete recovery evidence")
		})
	}
}
