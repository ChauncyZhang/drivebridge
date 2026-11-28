package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIRepositoryMembershipAdoptsOriginalAccountlessProbeWithoutNewAllowance(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	original, err := OpenRepository(dir)
	require.NoError(t, err)
	task, err := original.Enqueue(ctx, model.AITarget{DiagnosticCycle: "original-probe"}, "probe", "original")
	require.NoError(t, err)
	task, err = original.Cancel(ctx, task.ID)
	require.NoError(t, err)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	now := time.Now().UTC()
	_, err = original.ReserveCall(ctx, task.CycleID, "diagnose", limits, now)
	require.NoError(t, err)
	for _, plan := range []string{"one", "two", "three"} {
		require.NoError(t, original.ReservePlan(ctx, task.CycleID, plan))
	}
	require.NoError(t, original.Close())
	scope := repositoryProtectionScope()
	scope.Accounts = nil
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err, "an original accountless probe must not be stranded before protected startup")
	before, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	_, err = r.ScanHistoricalTasks(ctx, 500)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	scope.Accounts = repositoryProtectionScope().Accounts
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: before.Source})
	require.NoError(t, err)
	defer r.Close()
	after, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, before.Source, after.Source)
	require.Equal(t, before.Scope, after.Scope, "genesis accounts stay empty; membership cannot rewrite original scope")
	require.Equal(t, before.ScopeHash, after.ScopeHash)
	got, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task, got)
	_, err = r.HistoricalTaskInventory(ctx, nil, 500)
	require.NoError(t, err, "inventory keeps its original source/genesis hash")
	_, err = r.ReserveCall(ctx, "new-probe", "diagnose", limits, now)
	require.ErrorIs(t, err, ErrBudget)
	_, err = r.ReserveCall(ctx, task.CycleID, "diagnose", limits, now.Add(24*time.Hour))
	require.ErrorIs(t, err, ErrBudget)
	require.ErrorIs(t, r.ReservePlan(ctx, task.CycleID, "four"), ErrBudget)
	due, err := r.DueTasks(ctx, now.Add(time.Hour), 100)
	require.NoError(t, err)
	require.Empty(t, due, "scope adoption cannot revive canceled probes")
}

func TestAIRepositoryMembershipBootstrapKeepsGenesisAndMembershipDistinct(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	scope.Accounts = nil
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	genesis, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	scope.Accounts = repositoryProtectionScope().Accounts
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: genesis.Source})
	require.NoError(t, err)
	defer r.Close()
	req := bootstrapRequest(dir)
	req.ExpectedSource = genesis.Source
	live, err := r.RepositoryBootstrap(ctx, req)
	require.NoError(t, err, "original-bootstrap reader must understand evolved membership")
	require.True(t, ValidRepositoryBootstrap(req, live))
	require.Equal(t, genesis.ScopeHash, live.ScopeHash)
	require.Equal(t, genesis.Scope, *live.Scope)
	raw, err := json.Marshal(live)
	require.NoError(t, err)
	var output struct {
		Membership         RepositoryScope `json:"membership"`
		MembershipRevision uint64          `json:"membership_revision"`
	}
	require.NoError(t, json.Unmarshal(raw, &output))
	canonical, err := canonicalRepositoryScope(scope)
	require.NoError(t, err)
	require.Equal(t, canonical, output.Membership)
	require.Equal(t, uint64(2), output.MembershipRevision)
	require.NoError(t, r.Close())
	before := bootstrapTree(t, dir)
	offline, err := ReadRepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.Equal(t, live, offline)
	require.Equal(t, before, bootstrapTree(t, dir))
}

func TestAIRepositoryMembershipConfigGuardPrecedesAccountlessRootAndBudgetWrites(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	scope.Accounts = nil
	owned, release, err := platform.AdmitAIRepositoryProtection(ctx, domain, scope.ConfigID, false)
	require.NoError(t, err)
	limited, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel()
	r, err := OpenProtectedRepository(limited, dir, scope, domain, RepositoryOptions{})
	if r != nil {
		r.Close()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err))
	r, err = OpenProtectedRepository(owned, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err, "actual exclusive config ancestor may nest protected startup")
	defer r.Close()
	before, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	limited, cancel2 := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel2()
	_, err = r.ReserveCall(limited, "original-unbound-cycle", "diagnose", config.DefaultAISettings().Budgets, time.Now())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	after, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err, "readonly identity never reenters config protection")
	require.Equal(t, before, after)
	release()
	_, err = r.ReserveCall(ctx, "original-unbound-cycle", "diagnose", config.DefaultAISettings().Budgets, time.Now())
	require.NoError(t, err)
}

func TestAIRepositoryMembershipBackupFailureDoesNotAlterOriginalSealOrBudget(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	before, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	original := bootstrapTree(t, dir)
	scope.Accounts = append(scope.Accounts, RepositoryAccount{ProfileID: scope.Accounts[0].ProfileID, IdentityHash: "later-original-account"})
	denied := errors.New("actual membership backup denied")
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: before.Source, SpacePolicy: func(context.Context, string, int64) error { return denied }})
	if r != nil {
		r.Close()
	}
	require.ErrorIs(t, err, denied)
	require.Equal(t, original, bootstrapTree(t, dir))
}

func TestAIRepositoryMembershipRetainsHistoricalProfileEpochs(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	scope.Accounts[1].ProfileID = scope.Accounts[0].ProfileID
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err, "both original account epochs must remain represented")
	defer r.Close()
	for _, account := range scope.Accounts {
		failure := FailureScope{ConfigID: scope.ConfigID, ProfileID: account.ProfileID, IdentityHash: account.IdentityHash, MountID: model.MountID(uuid.NewString())}
		require.NoError(t, r.NoteFailureScan(ctx, failure, "waiting_worker", "original"))
	}
	foreign := scope.Accounts[0]
	foreign.IdentityHash = "unproven-third-account"
	require.ErrorIs(t, r.NoteFailureScan(ctx, FailureScope{ConfigID: scope.ConfigID, ProfileID: foreign.ProfileID, IdentityHash: foreign.IdentityHash}, "waiting_worker", "original"), model.ErrIdentityChanged)
}

func TestAIRepositoryMembershipExtensionPreservesOriginalBindingAndRawEvidence(t *testing.T) {
	ctx := context.Background()
	f := originalTargetBindingFixture(t, "stopped")
	bound, err := f.repo.BindTarget(ctx, f.task.ID, f.task.Revision, f.request, f.proof)
	require.NoError(t, err)
	before, err := f.repo.ProtectionIdentity(ctx)
	require.NoError(t, err)
	_, err = f.repo.ScanHistoricalTasks(ctx, 500)
	require.NoError(t, err)
	originalRows := historicalOriginalRows(t, f.repo)
	artifact, err := f.repo.Artifact(ctx, bound.TargetBinding)
	require.NoError(t, err)
	dir, domain := f.repo.dir, f.repo.protection.domain
	require.NoError(t, f.repo.Close())
	scope := f.scope
	scope.Accounts = append(append([]RepositoryAccount(nil), scope.Accounts...), RepositoryAccount{ProfileID: scope.Accounts[0].ProfileID, IdentityHash: "later-account-epoch"})
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{ExpectedSource: before.Source})
	require.NoError(t, err, "adding original membership cannot strand existing tasks/bindings")
	defer r.Close()
	after, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, before.Source, after.Source)
	require.Equal(t, before.ScopeHash, after.ScopeHash)
	require.Equal(t, before.Scope, after.Scope)
	require.Equal(t, originalRows, historicalOriginalRows(t, r))
	got, err := r.Task(ctx, bound.ID)
	require.NoError(t, err)
	require.Equal(t, bound.ActionTarget(), got.ActionTarget())
	gotArtifact, err := r.Artifact(ctx, bound.TargetBinding)
	require.NoError(t, err)
	require.Equal(t, artifact, gotArtifact)
	_, err = r.Evidence(ctx, bound.ID)
	require.NoError(t, err)
	_, err = r.HistoricalTaskInventory(ctx, nil, 500)
	require.NoError(t, err)
}

func TestAIRepositoryMembershipDoesNotRemovePreviousAccountsOnReopen(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	require.NoError(t, r.Close())
	before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	scope.Accounts = scope.Accounts[:1]
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	if r != nil {
		r.Close()
	}
	require.ErrorIs(t, err, model.ErrIdentityChanged)
	after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAIRepositoryMembershipDoesNotDispatchAnAmbiguousProfileEpoch(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	target := model.AITarget{Type: "file_entry", ProfileID: scope.Accounts[0].ProfileID, MountID: model.MountID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}
	task, err := r.Enqueue(ctx, target, "original-account", "original-input")
	require.NoError(t, err)
	require.NoError(t, r.Close())
	scope.Accounts = append(scope.Accounts, RepositoryAccount{ProfileID: target.ProfileID, IdentityHash: "different-original-account"})
	r, err = OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	due, err := r.DueTasks(ctx, time.Now().Add(time.Hour), 100)
	require.NoError(t, err)
	require.Empty(t, due, "membership is historical evidence, not permission to select an account for an old task")
	got, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task, got)
	_, err = r.Enqueue(ctx, target, "new-ambiguous", "new-input")
	require.ErrorIs(t, err, model.ErrIdentityChanged)
}
