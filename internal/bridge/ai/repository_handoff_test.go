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

func TestObservedRepositoryUpgradeRefusesActualOldProtectedLateWrite(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	require.NoError(t, os.MkdirAll(root, 0700))
	f := membershipProcessCase{Dir: filepath.Join(root, "ai"), Domain: filepath.Join(root, "domain"), Scope: repositoryProtectionScope()}
	file := filepath.Join(root, "case.json")
	membershipWriteCase(t, f, file)
	out, err := membershipOldCommand(t, file, "produce").CombinedOutput()
	require.NoError(t, err, "actual original producer: %s", out)
	original := membershipReadOldFixture(t, f.Dir)
	req := bootstrapRequest(f.Dir)
	req.ExpectedSource = original.Header.Source
	observed, err := ReadRepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	out, err = membershipOldCommand(t, file, "append").CombinedOutput()
	require.NoError(t, err, "actual original later accepted task: %s", out)
	before, err := os.ReadFile(filepath.Join(f.Dir, "ai.db"))
	require.NoError(t, err)
	r, err := OpenProtectedRepository(ctx, f.Dir, f.Scope, f.Domain, RepositoryOptions{ExpectedSource: original.Header.Source, ExpectedBootstrap: &observed})
	if r != nil {
		require.NoError(t, r.Close())
	}
	require.ErrorIs(t, err, model.ErrVersionChanged, "same source cannot hide a later original task/instance/revision")
	after, err := os.ReadFile(filepath.Join(f.Dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	fresh, err := ReadRepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	scope := f.Scope
	scope.Accounts = append(append([]RepositoryAccount(nil), scope.Accounts...), RepositoryAccount{ProfileID: scope.Accounts[0].ProfileID, IdentityHash: "later-verified-account"})
	r, err = OpenProtectedRepository(ctx, f.Dir, scope, f.Domain, RepositoryOptions{ExpectedSource: original.Header.Source, ExpectedBootstrap: &fresh})
	require.NoError(t, err)
	defer r.Close()
	membershipAssertOriginal(t, r, original)
	raw, err := os.ReadFile(filepath.Join(f.Dir, "old-appended-task.json"))
	require.NoError(t, err)
	var accepted Task
	require.NoError(t, json.Unmarshal(raw, &accepted))
	got, err := r.Task(ctx, accepted.ID)
	require.NoError(t, err)
	require.Equal(t, accepted, got)
	u := r.protection.proposedMember.Snapshot
	manifestRaw, err := os.ReadFile(filepath.Join(f.Dir, filepath.FromSlash(u.Manifest)))
	require.NoError(t, err)
	var manifest repositoryBackupManifest
	require.NoError(t, json.Unmarshal(manifestRaw, &manifest))
	require.NotNil(t, manifest.Observation)
	require.Equal(t, fresh, *manifest.Observation)
	require.Equal(t, hashJSON(fresh), u.ObservationSHA256)
}

func TestObservedRepositoryUpgradeRefusesReplacementDuringBackup(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	produceOldRepository(t, dir)
	observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	require.NoError(t, err)
	path := filepath.Join(dir, "ai.db")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	replaced := false
	r, err := OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{ExpectedBootstrap: &observed, SpacePolicy: func(context.Context, string, int64) error {
		if !replaced {
			require.NoError(t, os.Rename(path, path+".original"))
			require.NoError(t, os.WriteFile(path, raw, 0600))
			replaced = true
		}
		return nil
	}})
	if r != nil {
		require.NoError(t, r.Close())
	}
	require.True(t, replaced)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	for _, name := range []string{path, path + ".original"} {
		after, err := os.ReadFile(name)
		require.NoError(t, err)
		require.Equal(t, raw, after)
	}
}

func TestObservedRepositoryUpgradeRejectsInvalidObservationWithoutMutation(t *testing.T) {
	for _, fault := range []string{"file_missing", "file_foreign", "root", "fence", "revision", "header", "source"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			dir := filepath.Join(root, "ai")
			produceOldRepository(t, dir)
			observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
			require.NoError(t, err)
			before := bootstrapTree(t, dir)
			switch fault {
			case "file_missing":
				observed.FileIdentity = ""
			case "file_foreign":
				observed.FileIdentity = hashBytes([]byte("foreign-file"))
			case "root":
				observed.Root = filepath.Dir(dir)
			case "fence":
				observed.Fence = ""
			case "revision":
				observed.Revision++
			case "header":
				observed.HeaderSHA256 = hashBytes([]byte("foreign-header"))
			case "source":
				observed.Source = "inferred-account-source"
			}
			r, err := OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{ExpectedBootstrap: &observed})
			if r != nil {
				require.NoError(t, r.Close())
			}
			require.Error(t, err)
			require.Equal(t, before, bootstrapTree(t, dir))
		})
	}
}

func TestObservedRepositoryUpgradeRecordsIndependentCopyOfCallerSnapshot(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	require.NoError(t, os.MkdirAll(root, 0700))
	f := membershipProcessCase{Dir: filepath.Join(root, "ai"), Domain: filepath.Join(root, "domain"), Scope: repositoryProtectionScope()}
	file := filepath.Join(root, "case.json")
	membershipWriteCase(t, f, file)
	out, err := membershipOldCommand(t, file, "produce").CombinedOutput()
	require.NoError(t, err, "original producer: %s", out)
	observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(f.Dir))
	require.NoError(t, err)
	raw, err := json.Marshal(observed)
	require.NoError(t, err)
	var want RepositoryBootstrap
	require.NoError(t, json.Unmarshal(raw, &want))
	scope := f.Scope
	scope.Accounts = append(append([]RepositoryAccount(nil), scope.Accounts...), RepositoryAccount{ProfileID: scope.Accounts[0].ProfileID, IdentityHash: "verified-later-epoch"})
	mutated := false
	r, err := OpenProtectedRepository(ctx, f.Dir, scope, f.Domain, RepositoryOptions{ExpectedBootstrap: &observed, SpacePolicy: func(context.Context, string, int64) error {
		observed.Scope.Accounts[0].IdentityHash = "changed-caller-memory"
		mutated = true
		return nil
	}})
	require.NoError(t, err)
	defer r.Close()
	require.True(t, mutated)
	u := r.protection.proposedMember.Snapshot
	data, err := os.ReadFile(filepath.Join(f.Dir, filepath.FromSlash(u.Manifest)))
	require.NoError(t, err)
	var manifest repositoryBackupManifest
	require.NoError(t, json.Unmarshal(data, &manifest))
	require.NotNil(t, manifest.Observation)
	require.Equal(t, want, *manifest.Observation)
	require.Equal(t, hashJSON(want), u.ObservationSHA256)
}

func TestObservedRepositoryUpgradePreservesOriginalOnCopyFailure(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	old := produceOldRepository(t, dir)
	observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	require.NoError(t, err)
	before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	denied := errors.New("controlled observed backup interrupted")
	calls := 0
	r, err := OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{ExpectedBootstrap: &observed, SpacePolicy: func(context.Context, string, int64) error {
		calls++
		if calls >= 3 {
			return denied
		}
		return nil
	}})
	if r != nil {
		require.NoError(t, r.Close())
	}
	require.ErrorIs(t, err, denied)
	require.GreaterOrEqual(t, calls, 3)
	after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	r, err = OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{ExpectedBootstrap: &observed})
	require.NoError(t, err)
	defer r.Close()
	for _, task := range old.Tasks {
		got, err := r.Task(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, task, got)
	}
}

func TestObservedRepositoryUpgradeRefusesOriginalOldWriterThatDropsObservation(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	old := produceOldRepository(t, dir)
	scope := repositoryProtectionScope()
	domain := filepath.Join(root, "domain")
	observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	require.NoError(t, err)
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &observed})
	require.NoError(t, err)
	identity, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	u := r.protection.upgrade
	require.NoError(t, r.Close())
	f := membershipProcessCase{Dir: dir, Domain: domain, Scope: scope}
	file := filepath.Join(root, "case.json")
	membershipWriteCase(t, f, file)
	before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	out, err := membershipOldCommand(t, file, "inspect").CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "old writer must refuse before dropping sealed observation: %s", out)
	require.Equal(t, 82, exit.ExitCode())
	after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: identity.Source})
	require.NoError(t, err)
	defer r.Close()
	require.Equal(t, u, r.protection.upgrade)
	for _, task := range old.Tasks {
		got, err := r.Task(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, task, got)
	}
	require.NoError(t, verifyRepositoryUpgrade(ctx, dir, r.protection.scope, u))
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, "cannot-buy-new-budget", "diagnose", limits, time.Now().UTC())
	require.ErrorIs(t, err, ErrBudget)
}

func TestObservedRepositoryUpgradeSealsActualLegacyObservation(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	old := produceOldRepository(t, dir)
	observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	require.NoError(t, err)
	r, err := OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{ExpectedBootstrap: &observed})
	require.NoError(t, err)
	defer r.Close()
	for _, task := range old.Tasks {
		got, err := r.Task(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, task, got)
	}
	u := r.protection.upgrade
	raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(u.Manifest)))
	require.NoError(t, err)
	var manifest repositoryBackupManifest
	require.NoError(t, json.Unmarshal(raw, &manifest))
	require.NotNil(t, manifest.Observation, "standalone backup must retain exactly which original observation was adopted")
	require.Equal(t, observed, *manifest.Observation)
	require.Equal(t, hashJSON(observed), u.ObservationSHA256)
	require.NoError(t, verifyRepositoryUpgrade(ctx, dir, r.protection.scope, u))
}

func TestObservedRepositoryUpgradeRefusesEqualByteReplacement(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	produceOldRepository(t, dir)
	observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	require.NoError(t, err)
	path := filepath.Join(dir, "ai.db")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.Rename(path, path+".original"))
	require.NoError(t, os.WriteFile(path, raw, 0600))
	r, err := OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{ExpectedBootstrap: &observed})
	if r != nil {
		require.NoError(t, r.Close())
	}
	require.ErrorIs(t, err, model.ErrVersionChanged, "same bytes and logical header are not the original opened file")
	for _, name := range []string{path, path + ".original"} {
		after, err := os.ReadFile(name)
		require.NoError(t, err)
		require.Equal(t, raw, after)
	}
}

func TestObservedRepositoryUpgradeMissingOriginalNeverCreatesReplacement(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	produceOldRepository(t, dir)
	observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	require.NoError(t, err)
	require.NoError(t, os.Rename(dir, dir+".original"))
	r, err := OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{ExpectedBootstrap: &observed})
	if r != nil {
		require.NoError(t, r.Close())
	}
	require.Error(t, err, "missing original cannot become a fresh source/allowance")
	_, err = os.Lstat(dir)
	require.True(t, os.IsNotExist(err))
}

func TestObservedRepositoryUpgradePreHandoffFloor4WriterPreservesObservation(t *testing.T) {
	binary := os.Getenv("DRIVEBRIDGE_TEST_PRE_HANDOFF_BINARY")
	if binary == "" {
		t.Skip("exact original pre-handoff floor4 writer required")
	}
	ctx := context.Background()
	root := pipelineDir(t)
	dir := filepath.Join(root, "ai")
	old := produceOldRepository(t, dir)
	scope := repositoryProtectionScope()
	domain := filepath.Join(root, "domain")
	observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	require.NoError(t, err)
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &observed})
	require.NoError(t, err)
	u := r.protection.upgrade
	source := r.protection.source
	require.NoError(t, r.Close())
	file := filepath.Join(root, "case.json")
	membershipWriteCase(t, membershipProcessCase{Dir: dir, Domain: domain, Scope: scope}, file)
	command := exec.CommandContext(ctx, binary, "-test.run=^TestCodexOldProtectedAIFixture$")
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_TEST_AI3_CASE=" + file, "DRIVEBRIDGE_TEST_AI3_MODE=append"}
	out, err := command.CombinedOutput()
	require.NoError(t, err, "actual pre-handoff writer: %s", out)
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: source})
	require.NoError(t, err)
	defer r.Close()
	require.Equal(t, u, r.protection.upgrade)
	require.NoError(t, verifyRepositoryUpgrade(ctx, dir, r.protection.scope, u))
	for _, task := range old.Tasks {
		got, err := r.Task(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, task, got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "old-appended-task.json"))
	require.NoError(t, err)
	var accepted Task
	require.NoError(t, json.Unmarshal(raw, &accepted))
	got, err := r.Task(ctx, accepted.ID)
	require.NoError(t, err)
	require.Equal(t, accepted, got)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, "not-a-new-allowance", "diagnose", limits, old.Now)
	require.ErrorIs(t, err, ErrBudget)
}

func TestObservedRepositoryUpgradeRejectsRehashedWrongOriginalHeader(t *testing.T) {
	for _, fault := range []string{"header", "presence", "revision", "file_missing", "observation_missing", "observation_digest", "hash_missing"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			dir := filepath.Join(root, "ai")
			produceOldRepository(t, dir)
			observed, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
			require.NoError(t, err)
			r, err := OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{ExpectedBootstrap: &observed})
			require.NoError(t, err)
			u, scope := r.protection.upgrade, r.protection.scope
			require.NoError(t, r.Close())
			path := filepath.Join(dir, filepath.FromSlash(u.Manifest))
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			var m repositoryBackupManifest
			require.NoError(t, json.Unmarshal(raw, &m))
			switch fault {
			case "header":
				m.Observation.HeaderSHA256 = hashBytes([]byte("rehashed-foreign-header"))
			case "presence":
				m.Observation.HasTasks = !m.Observation.HasTasks
			case "revision":
				m.Observation.Revision++
			case "file_missing":
				m.Observation.FileIdentity = ""
			case "observation_digest":
				m.Observation.FileIdentity = hashBytes([]byte("foreign-historical-file"))
			case "observation_missing":
				m.Observation = nil
			case "hash_missing":
				u.ObservationSHA256 = ""
			}
			if fault != "hash_missing" && fault != "observation_digest" && m.Observation != nil {
				u.ObservationSHA256 = hashJSON(m.Observation)
			}
			raw, err = json.Marshal(m)
			require.NoError(t, err)
			u.ManifestSHA256 = hashBytes(raw)
			require.NoError(t, os.WriteFile(path, raw, 0600))
			require.ErrorIs(t, verifyRepositoryUpgrade(ctx, dir, scope, u), ErrEvidenceIntegrity, "matching outer hashes cannot turn a foreign observation into the original backed-up header")
		})
	}
}
