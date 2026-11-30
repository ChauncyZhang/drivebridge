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
)

type membershipProcessCase struct {
	Dir, Domain string
	Scope       RepositoryScope
	Source      string
}
type membershipOldFixture struct {
	Tasks    []Task
	Header   RepositoryIdentity
	Artifact string
	Now      time.Time
}

func membershipOldCommand(t *testing.T, file, mode string) *exec.Cmd {
	t.Helper()
	binary := os.Getenv("DRIVEBRIDGE_TEST_OLD_AI3_BINARY")
	if binary == "" {
		t.Skip("exact original protected3 writer required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestCodexOldProtectedAIFixture$")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_TEST_AI3_CASE=" + file, "DRIVEBRIDGE_TEST_AI3_MODE=" + mode}
	return cmd
}
func membershipWriteCase(t *testing.T, f membershipProcessCase, file string) {
	t.Helper()
	raw, err := json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, raw, 0600))
}
func membershipReadOldFixture(t *testing.T, dir string) membershipOldFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "old-protected-fixture.json"))
	require.NoError(t, err)
	var original membershipOldFixture
	require.NoError(t, json.Unmarshal(raw, &original))
	require.Len(t, original.Tasks, 2)
	return original
}
func membershipAssertOriginal(t *testing.T, r *Repository, f membershipOldFixture) {
	t.Helper()
	ctx := context.Background()
	header, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, f.Header.Source, header.Source)
	require.Equal(t, f.Header.Scope, header.Scope)
	require.Equal(t, f.Header.ScopeHash, header.ScopeHash)
	for _, task := range f.Tasks {
		got, err := r.Task(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, task, got)
	}
	artifact, err := r.Artifact(ctx, f.Artifact)
	require.NoError(t, err)
	require.Equal(t, []byte("exact original protected3 artifact"), artifact)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, "another-cycle", "diagnose", limits, f.Now)
	var daily *BudgetError
	require.ErrorAs(t, err, &daily)
	require.Equal(t, "daily_calls", daily.Dimension)
	_, err = r.ReserveCall(ctx, f.Tasks[0].CycleID, "diagnose", limits, f.Now.Add(24*time.Hour))
	var cycle *BudgetError
	require.ErrorAs(t, err, &cycle)
	require.Equal(t, "cycle_calls", cycle.Dimension)
	require.ErrorIs(t, r.ReservePlan(ctx, f.Tasks[0].CycleID, "four"), ErrBudget)
	require.ErrorIs(t, r.ReserveEntryCycle(ctx, string(f.Tasks[0].Target.EntryID), "four", f.Now), ErrBudget)
}

func TestAIRepositoryMembershipPreservesExactOldProtectedWriterAndRefusesDowngrade(t *testing.T) {
	root := pipelineDir(t)
	require.NoError(t, os.MkdirAll(root, 0700))
	f := membershipProcessCase{Dir: filepath.Join(root, "ai"), Domain: filepath.Join(root, "domain"), Scope: repositoryProtectionScope()}
	file := filepath.Join(root, "case.json")
	membershipWriteCase(t, f, file)
	out, err := membershipOldCommand(t, file, "produce").CombinedOutput()
	require.NoError(t, err, "actual old producer: %s", out)
	original := membershipReadOldFixture(t, f.Dir)
	scope := f.Scope
	scope.Accounts = append(append([]RepositoryAccount(nil), scope.Accounts...), RepositoryAccount{ProfileID: scope.Accounts[0].ProfileID, IdentityHash: "later-verified-account"})
	r, err := OpenProtectedRepository(context.Background(), f.Dir, scope, f.Domain, RepositoryOptions{ExpectedSource: original.Header.Source})
	require.NoError(t, err)
	membershipAssertOriginal(t, r, original)
	backup := filepath.Dir(filepath.Join(f.Dir, filepath.FromSlash(r.protection.proposedMember.Snapshot.Manifest)))
	standalone := filepath.Join(root, "standalone")
	copyRepositoryFixture(t, backup, standalone)
	require.NoError(t, r.Close())
	before := bootstrapTree(t, f.Dir)
	out, err = membershipOldCommand(t, file, "inspect").CombinedOutput()
	var exit *exec.ExitError
	require.True(t, errors.As(err, &exit), "old writer accepted new floor: %s", out)
	require.Equal(t, 82, exit.ExitCode(), "wrong refusal: %s", out)
	require.Contains(t, string(out), "OLD_PROTECTED_AI_REFUSED")
	require.Equal(t, before, bootstrapTree(t, f.Dir))
	require.NoError(t, os.Rename(f.Dir, f.Dir+"-unavailable"))
	recovery, err := OpenProtectedRepository(context.Background(), standalone, f.Scope, f.Domain, RepositoryOptions{ExpectedSource: original.Header.Source})
	require.NoError(t, err)
	defer recovery.Close()
	membershipAssertOriginal(t, recovery, original)
}

func TestAIRepositoryMembershipExcludesActualLiveOldWriterAndKeepsLaterCommit(t *testing.T) {
	root := pipelineDir(t)
	require.NoError(t, os.MkdirAll(root, 0700))
	f := membershipProcessCase{Dir: filepath.Join(root, "ai"), Domain: filepath.Join(root, "domain"), Scope: repositoryProtectionScope()}
	file := filepath.Join(root, "case.json")
	membershipWriteCase(t, f, file)
	old := membershipOldCommand(t, file, "hold")
	input, err := old.StdinPipe()
	require.NoError(t, err)
	output, err := old.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, old.Start())
	defer func() { _ = input.Close(); _ = old.Process.Kill(); _ = old.Wait() }()
	reader := bufio.NewReader(output)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "OLD_PROTECTED_AI_READY", strings.TrimSpace(line))
	original := membershipReadOldFixture(t, f.Dir)
	scope := f.Scope
	scope.Accounts = append(append([]RepositoryAccount(nil), scope.Accounts...), RepositoryAccount{ProfileID: scope.Accounts[0].ProfileID, IdentityHash: "later-account"})
	r, err := OpenProtectedRepository(context.Background(), f.Dir, scope, f.Domain, RepositoryOptions{ExpectedSource: original.Header.Source})
	if r != nil {
		r.Close()
	}
	require.Error(t, err, "cannot upgrade while original old bbolt owner is live")
	_, err = os.Stat(filepath.Join(f.Dir, "upgrades"))
	require.True(t, os.IsNotExist(err), "no membership backup/floor write before original owner drains")
	_, err = io.WriteString(input, "write\n")
	require.NoError(t, err)
	line, err = reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "OLD_PROTECTED_AI_WROTE", strings.TrimSpace(line))
	_, err = io.WriteString(input, "close\n")
	require.NoError(t, err)
	require.NoError(t, old.Wait())
	r, err = OpenProtectedRepository(context.Background(), f.Dir, scope, f.Domain, RepositoryOptions{ExpectedSource: original.Header.Source})
	require.NoError(t, err)
	defer r.Close()
	membershipAssertOriginal(t, r, original)
	tasks, err := r.Tasks(context.Background())
	require.NoError(t, err)
	require.Len(t, tasks, 3, "backup must include the original commit after failed upgrade")
}

type membershipBackupExitContext struct {
	context.Context
	dir string
}

func (c membershipBackupExitContext) Err() error {
	paths, _ := filepath.Glob(filepath.Join(c.dir, "upgrades", "*", "manifest.json"))
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		var m repositoryBackupManifest
		if err == nil && json.Unmarshal(raw, &m) == nil && m.BeforeSchema == "3" {
			os.Exit(80)
		}
	}
	return c.Context.Err()
}
func TestAIRepositoryMembershipCrashHelper(t *testing.T) {
	mode := os.Getenv("DRIVEBRIDGE_AI_MEMBERSHIP_CRASH")
	if mode == "" {
		t.Skip("membership subprocess helper")
	}
	raw, err := os.ReadFile(os.Getenv("DRIVEBRIDGE_AI_MEMBERSHIP_CASE"))
	require.NoError(t, err)
	var f membershipProcessCase
	require.NoError(t, json.Unmarshal(raw, &f))
	var ctx context.Context = context.Background()
	if mode == "after_backup" {
		ctx = membershipBackupExitContext{Context: ctx, dir: f.Dir}
	}
	r, err := OpenProtectedRepository(ctx, f.Dir, f.Scope, f.Domain, RepositoryOptions{ExpectedSource: f.Source})
	require.NoError(t, err)
	_, err = r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	os.Exit(81)
}

func TestAIRepositoryMembershipProcessCrashResumesOriginalWithoutStaleBackup(t *testing.T) {
	for _, phase := range []string{"after_backup", "after_commit"} {
		t.Run(phase, func(t *testing.T) {
			root := pipelineDir(t)
			require.NoError(t, os.MkdirAll(root, 0700))
			f := membershipProcessCase{Dir: filepath.Join(root, "ai"), Domain: filepath.Join(root, "domain"), Scope: repositoryProtectionScope()}
			oldFile := filepath.Join(root, "old.json")
			membershipWriteCase(t, f, oldFile)
			out, err := membershipOldCommand(t, oldFile, "produce").CombinedOutput()
			require.NoError(t, err, "original producer: %s", out)
			original := membershipReadOldFixture(t, f.Dir)
			f.Source = original.Header.Source
			f.Scope.Accounts = append(append([]RepositoryAccount(nil), f.Scope.Accounts...), RepositoryAccount{ProfileID: f.Scope.Accounts[0].ProfileID, IdentityHash: "next-original-account"})
			file := filepath.Join(root, "membership.json")
			membershipWriteCase(t, f, file)
			exe, err := os.Executable()
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, exe, "-test.run=^TestAIRepositoryMembershipCrashHelper$")
			child.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_AI_MEMBERSHIP_CRASH=" + phase, "DRIVEBRIDGE_AI_MEMBERSHIP_CASE=" + file}
			out, err = child.CombinedOutput()
			var exit *exec.ExitError
			require.True(t, errors.As(err, &exit), "missing process crash: %s", out)
			want := 81
			if phase == "after_backup" {
				want = 80
			}
			require.Equal(t, want, exit.ExitCode(), "wrong durable boundary: %s", out)
			backups, err := filepath.Glob(filepath.Join(f.Dir, "upgrades", "*", "manifest.json"))
			require.NoError(t, err)
			require.Len(t, backups, 1)
			before, err := os.ReadFile(backups[0])
			require.NoError(t, err)
			var later Task
			if phase == "after_backup" {
				out, err = membershipOldCommand(t, oldFile, "append").CombinedOutput()
				require.NoError(t, err, "compatible old writer after uncommitted backup: %s", out)
				raw, err := os.ReadFile(filepath.Join(f.Dir, "old-appended-task.json"))
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(raw, &later))
			}
			r, err := OpenProtectedRepository(context.Background(), f.Dir, f.Scope, f.Domain, RepositoryOptions{ExpectedSource: f.Source})
			require.NoError(t, err)
			defer r.Close()
			membershipAssertOriginal(t, r, original)
			if later.ID != "" {
				got, err := r.Task(context.Background(), later.ID)
				require.NoError(t, err)
				require.Equal(t, later, got)
			}
			after, err := os.ReadFile(backups[0])
			require.NoError(t, err)
			require.Equal(t, before, after, "earlier complete recovery point remains byte-identical")
		})
	}
}
