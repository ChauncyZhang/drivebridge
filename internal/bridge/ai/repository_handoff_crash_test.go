package ai

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

type observedHandoffCrashCase struct {
	Dir, Domain, Phase string
	Scope              RepositoryScope
	Observed           RepositoryBootstrap
}
type observedHandoffCrashContext struct {
	context.Context
	dir string
}

func (c *observedHandoffCrashContext) Err() error {
	manifests, _ := filepath.Glob(filepath.Join(c.dir, "upgrades", "*", "manifest.json"))
	for _, path := range manifests {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var m repositoryBackupManifest
		if json.Unmarshal(raw, &m) == nil && m.Observation != nil {
			os.Exit(85)
		}
	}
	return c.Context.Err()
}
func TestObservedRepositoryUpgradeCrashHelper(t *testing.T) {
	file := os.Getenv("DRIVEBRIDGE_OWNED_HANDOFF_CASE")
	if file == "" {
		t.Skip("owned original handoff crash subprocess")
	}
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	var f observedHandoffCrashCase
	require.NoError(t, json.Unmarshal(raw, &f))
	var ctx context.Context = context.Background()
	if f.Phase == "prepared" {
		ctx = &observedHandoffCrashContext{Context: ctx, dir: f.Dir}
	}
	r, err := OpenProtectedRepository(ctx, f.Dir, f.Scope, f.Domain, RepositoryOptions{ExpectedBootstrap: &f.Observed})
	require.NoError(t, err)
	if f.Phase == "committed" {
		os.Exit(86)
	}
	require.NoError(t, r.Close())
	t.Fatal("child missed original requested crash boundary")
}
func TestObservedRepositoryUpgradeOriginalSourceSurvivesProcessCrash(t *testing.T) {
	for _, phase := range []string{"prepared", "committed"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			require.NoError(t, os.MkdirAll(root, 0700))
			originalCase := membershipProcessCase{Dir: filepath.Join(root, "ai"), Domain: filepath.Join(root, "domain"), Scope: repositoryProtectionScope()}
			file := filepath.Join(root, "old-case.json")
			membershipWriteCase(t, originalCase, file)
			out, err := membershipOldCommand(t, file, "produce").CombinedOutput()
			require.NoError(t, err, "exact original producer: %s", out)
			original := membershipReadOldFixture(t, originalCase.Dir)
			before, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(originalCase.Dir))
			require.NoError(t, err)
			scope := originalCase.Scope
			scope.Accounts = append(append([]RepositoryAccount(nil), scope.Accounts...), RepositoryAccount{ProfileID: scope.Accounts[0].ProfileID, IdentityHash: "later-verified-original-epoch"})
			f := observedHandoffCrashCase{Dir: originalCase.Dir, Domain: originalCase.Domain, Phase: phase, Scope: scope, Observed: before}
			raw, err := json.Marshal(f)
			require.NoError(t, err)
			crashFile := filepath.Join(root, "crash.json")
			require.NoError(t, os.WriteFile(crashFile, raw, 0600))
			executable, err := os.Executable()
			require.NoError(t, err)
			limited, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			command := exec.CommandContext(limited, executable, "-test.run=^TestObservedRepositoryUpgradeCrashHelper$")
			command.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_OWNED_HANDOFF_CASE=" + crashFile}
			out, err = command.CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "actual crash: %s", out)
			want := 85
			if phase == "committed" {
				want = 86
			}
			require.Equal(t, want, exit.ExitCode())
			if phase == "committed" {
				data, err := os.ReadFile(filepath.Join(f.Dir, "ai.db"))
				require.NoError(t, err)
				r, err := OpenProtectedRepository(ctx, f.Dir, scope, f.Domain, RepositoryOptions{ExpectedBootstrap: &before})
				if r != nil {
					r.Close()
				}
				require.ErrorIs(t, err, model.ErrVersionChanged, "original pre-commit observation cannot authorize another post-crash transition")
				after, err := os.ReadFile(filepath.Join(f.Dir, "ai.db"))
				require.NoError(t, err)
				require.Equal(t, data, after)
			}
			fresh, err := ReadRepositoryBootstrap(ctx, expectedBootstrapRequest(scope.ConfigID, before))
			require.NoError(t, err)
			if phase == "prepared" {
				require.Equal(t, before, fresh, "uncommitted crash resumes original persisted observation/request")
			}
			r, err := OpenProtectedRepository(ctx, f.Dir, scope, f.Domain, RepositoryOptions{ExpectedBootstrap: &fresh})
			require.NoError(t, err)
			defer r.Close()
			membershipAssertOriginal(t, r, original)
			latest := r.protection.memberChain[len(r.protection.memberChain)-1].Snapshot
			require.Equal(t, hashJSON(before), latest.ObservationSHA256)
		})
	}
}
