package ai

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestRepositoryChargeFencePreservesOriginalAndRefusesUncoordinatedWriters(t *testing.T) {
	ctx := context.Background()
	for _, base := range []string{"3", "4"} {
		t.Run(base, func(t *testing.T) {
			root := pipelineDir(t)
			dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
			scope := repositoryProtectionScope()
			if base == "4" {
				scope.Accounts = nil
			}
			legacy, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
			require.NoError(t, err)
			var task Task
			if base == "4" {
				s := config.DefaultAISettings()
				s.Mode, s.Endpoint, s.Model, s.SecretRef = "diagnose", "https://responses.example/v1/responses", "controlled-model", "local:"+uuid.NewString()
				task, err = legacy.EnqueueConnectionProbe(ctx, scope.ConfigID, s)
			} else {
				task, err = legacy.Enqueue(ctx, model.AITarget{Type: "file_entry", MountID: model.MountID(uuid.NewString()), ProfileID: scope.Accounts[0].ProfileID, EntryID: model.EntryID(uuid.NewString()), DiagnosticCycle: "original-cycle"}, "diagnose", "original-input")
			}
			require.NoError(t, err)
			task, err = legacy.Cancel(ctx, task.ID)
			require.NoError(t, err)
			now := time.Now().UTC()
			limits := config.DefaultAISettings().Budgets
			_, err = legacy.ReserveCall(ctx, task.CycleID, "diagnose", limits, now)
			require.NoError(t, err)
			req := RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
			original, err := legacy.RepositoryBootstrap(ctx, req)
			require.NoError(t, err)
			require.Equal(t, base, original.Floor)
			require.NoError(t, legacy.Close())
			install := uuid.NewString()
			active, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &original, ChargeInstallation: install})
			require.NoError(t, err)
			req.ExpectedSource = original.Source
			updated, err := active.RepositoryBootstrap(ctx, req)
			require.NoError(t, err)
			require.Equal(t, "5", updated.Floor)
			require.Equal(t, install, updated.ChargeInstallation)
			require.Equal(t, original.Source, updated.Source)
			require.Equal(t, original.ScopeHash, updated.ScopeHash)
			require.Equal(t, original.MembershipHash, updated.MembershipHash)
			got, err := active.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task, got)
			raw, err := active.BudgetUsage(ctx, limits.DailyCalls, now)
			require.NoError(t, err)
			require.Equal(t, 1, raw.Used)
			_, err = active.ReserveCall(ctx, "uncoordinated-cycle", "diagnose", limits, now)
			require.ErrorIs(t, err, ErrRepositoryProtectionRequired)
			require.NoError(t, active.Close())
			file := filepath.Join(dir, "ai.db")
			before, err := os.ReadFile(file)
			require.NoError(t, err)
			_, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
			require.ErrorIs(t, err, ErrRepositoryProtectionRequired)
			_, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ChargeInstallation: uuid.NewString()})
			require.ErrorIs(t, err, model.ErrIdentityChanged)
			after, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, before, after)
			read, err := ReadRepositoryBootstrap(ctx, req)
			require.NoError(t, err)
			require.Equal(t, updated, read)
			snapshot := RepositoryTaskRequest{Bootstrap: req, Snapshot: read, ID: task.ID}
			observed, err := ReadRepositorySnapshotTask(ctx, snapshot)
			require.NoError(t, err)
			require.Equal(t, &task, observed)
			snapshot.ID = uuid.NewString()
			absent, err := ReadRepositorySnapshotTask(ctx, snapshot)
			require.NoError(t, err)
			require.Nil(t, absent)
			after, err = os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, before, after, "offline queries do not modify the original repository")
			reopened, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &read, ChargeInstallation: install})
			require.NoError(t, err)
			require.NoError(t, reopened.Close())
		})
	}
}

func TestRepositoryChargeFenceRejectsActualPreFenceProtectedWriter(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	// Older writer sees an otherwise supported protected membership root.
	produce, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	require.NoError(t, produce.Close())
	scope.Accounts = append(scope.Accounts, RepositoryAccount{ProfileID: model.ProfileID(uuid.NewString()), IdentityHash: "another-proven-account"})
	produce, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	require.NoError(t, produce.Close())
	caseFile := filepath.Join(root, "old-case.json")
	membershipWriteCase(t, membershipProcessCase{Dir: dir, Domain: domain, Scope: scope}, caseFile)
	old := membershipOldCommand(t, caseFile, "append")
	output, err := old.CombinedOutput()
	require.NoError(t, err, "%s", output)
	req := RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
	before, err := ReadRepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "4", before.Floor)
	upgraded, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &before, ChargeInstallation: uuid.NewString()})
	require.NoError(t, err)
	require.NoError(t, upgraded.Close())
	raw, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	output, err = membershipOldCommand(t, caseFile, "inspect").CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "pre-fence writer unexpectedly accepted new owner: %s", output)
	require.Equal(t, 82, exit.ExitCode(), "%s", output)
	after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, raw, after)
}

func TestRepositoryChargeFenceRemainsThroughOriginalMembershipEvolution(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	install := uuid.NewString()
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ChargeInstallation: install})
	require.NoError(t, err)
	req := RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
	first, err := r.RepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "3", first.ChargeBaseFloor)
	require.NoError(t, r.Close())
	req.ExpectedSource = first.Source
	current := scope
	current.Accounts = append(append([]RepositoryAccount(nil), scope.Accounts...), RepositoryAccount{ProfileID: model.ProfileID(uuid.NewString()), IdentityHash: "verified-additional-original-account"})
	r, err = OpenProtectedRepository(ctx, dir, current, domain, RepositoryOptions{ExpectedBootstrap: &first, ChargeInstallation: install})
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()
	next, err := r.RepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "5", next.Floor)
	require.Equal(t, "4", next.ChargeBaseFloor)
	require.Equal(t, install, next.ChargeInstallation)
	require.Equal(t, first.Source, next.Source)
	require.Equal(t, first.ScopeHash, next.ScopeHash)
	require.NotNil(t, next.Membership)
	require.ElementsMatch(t, current.Accounts, next.Membership.Accounts)
}

func TestRepositoryChargeFenceKeepsLegacyTypedTaskPendingOriginalOwnership(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	legacy, err := OpenRepository(dir)
	require.NoError(t, err)
	originalTarget := model.AITarget{Type: "file_entry", ProfileID: scope.Accounts[0].ProfileID,
		MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}
	original, err := legacy.Enqueue(ctx, originalTarget, "format", "original-format-input")
	require.NoError(t, err)
	header, err := legacy.RepositoryBootstrap(ctx, RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()})
	require.NoError(t, err)
	require.NoError(t, legacy.Close())

	protected, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &header, ChargeInstallation: uuid.NewString()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = protected.Close() })
	freshTarget := originalTarget
	freshTarget.EntryID = model.EntryID(uuid.NewString())
	fresh, err := protected.Enqueue(ctx, freshTarget, "format", "new-authenticated-format-input")
	require.NoError(t, err)
	due, err := protected.DueTasks(ctx, time.Now(), 10)
	require.NoError(t, err)
	require.Len(t, due, 1, "the typed original task has no established original store or account owner")
	require.Equal(t, fresh.ID, due[0].ID, "newly accepted current protected work stays eligible")
	retained, err := protected.Task(ctx, original.ID)
	require.NoError(t, err)
	require.Equal(t, original, retained, "closed admission must preserve the original task and cycle")
	require.ErrorIs(t, protected.ReservePlan(ctx, fresh.CycleID, "plan-without-coordination"), ErrRepositoryProtectionRequired)
	fresh.CycleID = "current-cycle-confirmed-by-capture"
	fresh.State = "diagnosing"
	fresh, err = protected.SaveTask(ctx, fresh)
	require.NoError(t, err)

	intakeScope := FailureScope{ConfigID: scope.ConfigID, MountID: originalTarget.MountID, ProfileID: originalTarget.ProfileID, IdentityHash: scope.Accounts[0].IdentityHash}
	_, err = protected.AcceptFailurePage(ctx, intakeScope, intakeFixturePage(intakeScope, 1), 20)
	require.NoError(t, err)
	intake := intakeTask(t, protected, "entry-1")
	latest, err := protected.RepositoryBootstrap(ctx, RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()})
	require.NoError(t, err)
	require.NoError(t, protected.Close())
	reopened, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &latest, ChargeInstallation: latest.ChargeInstallation})
	require.NoError(t, err)
	defer reopened.Close()
	afterRestart, err := reopened.DueTasks(ctx, time.Now(), 10)
	require.NoError(t, err)
	require.Len(t, afterRestart, 2)
	require.ElementsMatch(t, []string{fresh.ID, intake.ID}, []string{afterRestart[0].ID, afterRestart[1].ID})
}

func TestNativeResourceEntryQuotaUsesTheSameObjectAcrossLocalTargets(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	repo, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, filepath.Join(root, "domain"), RepositoryOptions{ChargeInstallation: uuid.NewString()})
	require.NoError(t, err)
	defer repo.Close()
	coordinated := repo.WithBudgetAdmission(func(context.Context, CoordinatedBudgetRequest) (CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return CoordinatedBudgetUsage{}, func(context.Context, string) error { return nil }, func() {}, nil
	})
	at := time.Now().UTC()
	physical := model.AIResourceHash(scope.Accounts[0].IdentityHash, model.KindFile, "shared-provider-object")
	task := func(id string, digest string) Task {
		target := model.AITarget{Type: "file_entry", ProfileID: scope.Accounts[0].ProfileID,
			MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}
		return Task{ID: uuid.NewString(), Target: target, CycleID: id,
			Capture: &model.AICapture{Expected: model.AIExpected{Target: target}, ResourceHash: digest}}
	}
	for _, id := range []string{"first", "second", "third"} {
		require.NoError(t, coordinated.reserveTaskEntryCycle(ctx, task(id, physical), at))
	}
	fourth := task("fourth", physical)
	require.ErrorIs(t, coordinated.reserveTaskEntryCycle(ctx, fourth, at), ErrBudget)
	anotherAccount := model.AIResourceHash("another-account", model.KindFile, "shared-provider-object")
	require.NoError(t, coordinated.reserveTaskEntryCycle(ctx, task("fourth", anotherAccount), at))
	fourth.Capture.Expected.Target.EntryID = model.EntryID(uuid.NewString())
	require.ErrorIs(t, coordinated.reserveTaskEntryCycle(ctx, fourth, at), model.ErrIdentityChanged)
}

func TestRepositoryChargeFenceRefusesMissingNativeAdmissionTables(t *testing.T) {
	for _, table := range []string{originalEntryAliasesBucket, nativeTaskAdmissionBucket} {
		t.Run(table, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
			scope := repositoryProtectionScope()
			installation := uuid.NewString()
			repo, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ChargeInstallation: installation})
			require.NoError(t, err)
			require.NoError(t, repo.Close())

			db, err := bolt.Open(filepath.Join(dir, "ai.db"), 0600, &bolt.Options{Timeout: time.Second})
			require.NoError(t, err)
			require.NoError(t, db.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte(table)) }))
			require.NoError(t, db.Close())
			raw, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			req := RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
			_, err = ReadRepositoryBootstrap(ctx, req)
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
			opened, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ChargeInstallation: installation})
			if opened != nil {
				require.NoError(t, opened.Close())
			}
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
			after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
			require.NoError(t, err)
			require.Equal(t, raw, after, "opening an incomplete original repository never fabricates an empty admission table")
		})
	}
}

func TestNativeIntakeReadmitsVerifiedOldTaskWithoutUsingAnUnownedSlot(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	mount := model.MountID(uuid.NewString())
	failureScope := FailureScope{ConfigID: scope.ConfigID, MountID: mount,
		ProfileID: scope.Accounts[0].ProfileID, IdentityHash: scope.Accounts[0].IdentityHash}
	old, err := OpenRepository(dir)
	require.NoError(t, err)
	page := intakeFixturePage(failureScope, 2)
	_, err = old.AcceptFailurePage(ctx, failureScope, page, 1)
	require.NoError(t, err)
	original := intakeTask(t, old, "entry-1")
	canceled := intakeTask(t, old, "entry-2")
	canceled, err = old.Cancel(ctx, canceled.ID)
	require.NoError(t, err)
	orphanShape := model.AITarget{Type: "file_entry", MountID: mount, ProfileID: failureScope.ProfileID, EntryID: "legacy-unowned"}
	orphan, err := old.Enqueue(ctx, orphanShape, "format", "legacy-unowned")
	require.NoError(t, err)
	req := RepositoryBootstrapRequest{Root: dir, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
	header, err := old.RepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.NoError(t, old.Close())

	native, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedBootstrap: &header, ChargeInstallation: uuid.NewString()})
	require.NoError(t, err)
	defer native.Close()
	currentShape := orphanShape
	currentShape.EntryID = "new-current"
	current, err := native.EnqueueWithLimit(ctx, currentShape, "format", "new-current", 1)
	require.NoError(t, err, "unowned retained tasks consume no active slot")
	health, err := native.FailureHealth(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, health.Active)
	require.Equal(t, 3, health.Pending, "retained originals remain observable")

	require.NoError(t, native.PromoteFailureWaiting(ctx, 1, []FailureScope{failureScope}))
	due, err := native.DueTasks(ctx, time.Now(), 10)
	require.NoError(t, err)
	require.Len(t, due, 1)
	require.Equal(t, current.ID, due[0].ID)
	_, err = native.Cancel(ctx, current.ID)
	require.NoError(t, err)
	require.NoError(t, native.NoteFailureScan(ctx, failureScope, "waiting_worker", "worker_unavailable"))
	require.NoError(t, native.PromoteFailureWaiting(ctx, 1, []FailureScope{failureScope}))
	due, err = native.DueTasks(ctx, time.Now(), 10)
	require.NoError(t, err)
	require.Empty(t, due, "persisted evidence cannot replace a complete current worker scan")
	empty := page
	empty.After, empty.Items, empty.Removed = page.Next, nil, nil
	_, err = native.AcceptFailurePage(ctx, failureScope, empty, 0)
	require.NoError(t, err)

	require.NoError(t, native.PromoteFailureWaiting(ctx, 1, []FailureScope{failureScope}))
	due, err = native.DueTasks(ctx, time.Now(), 10)
	require.NoError(t, err)
	require.Len(t, due, 1, "one verified original becomes eligible once the slot opens")
	require.Equal(t, original.ID, due[0].ID)
	require.Equal(t, original.CycleID, due[0].CycleID)
	require.Equal(t, original.OwnerKey, due[0].OwnerKey)
	require.Equal(t, original.EpisodeID, due[0].EpisodeID)
	require.Equal(t, original.OriginalFailure, due[0].OriginalFailure)
	unbound, err := native.Task(ctx, orphan.ID)
	require.NoError(t, err)
	require.Equal(t, orphan, unbound)
	unchanged, err := native.Task(ctx, canceled.ID)
	require.NoError(t, err)
	require.Equal(t, canceled, unchanged, "a matching live failure cannot revive an original canceled task")

}
