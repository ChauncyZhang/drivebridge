package manager

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAIHistoricalBindingUsesRegisteredOriginalSourceAndActualOwner(t *testing.T) {
	for _, mode := range []string{"worker", "offline", "unregistered", "wrong_source", "foreign_profile", "first_added_account", "historical_profile_epoch"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, o, s := snapshotFixture(t)
			en, err := s.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "original-object"})
			require.NoError(t, err)
			history, err := s.HistoryProtection(ctx)
			require.NoError(t, err)
			if mode != "unregistered" {
				_, err = m.registerHistoryRoot(ctx, o)
				require.NoError(t, err)
				source := history.Source
				if mode == "wrong_source" {
					source = uuid.NewString()
				}
				_, err = m.bindHistoryRoot(ctx, o, source)
				require.NoError(t, err)
			}
			dir := filepath.Join(filepath.Dir(filepath.Dir(o.Root)), "ai", hashConfig(o.ConfigFile))
			old, err := ai.OpenRepository(dir)
			require.NoError(t, err)
			original, err := old.Enqueue(ctx, model.AITarget{MountID: o.Scope.MountID, EntryID: en.ID}, "original", "original-input")
			require.NoError(t, err)
			require.NoError(t, old.Close())
			scope := ai.RepositoryScope{ConfigID: hashConfig(o.ConfigFile), Accounts: []ai.RepositoryAccount{{ProfileID: o.Scope.ProfileID, IdentityHash: o.Scope.IdentityHash}}}
			if mode == "foreign_profile" {
				scope.Accounts[0].ProfileID = model.ProfileID(uuid.NewString())
				scope.Accounts[0].IdentityHash = "different-verified-account"
			}
			initialScope := scope
			if mode == "first_added_account" {
				initialScope.Accounts = nil
			}
			if mode == "historical_profile_epoch" {
				initialScope.Accounts = []ai.RepositoryAccount{{ProfileID: o.Scope.ProfileID, IdentityHash: "original-prior-account-epoch"}}
			}
			repo, err := ai.OpenProtectedRepository(ctx, dir, initialScope, m.domain, ai.RepositoryOptions{})
			require.NoError(t, err)
			if mode == "first_added_account" || mode == "historical_profile_epoch" {
				genesis, err := repo.ProtectionIdentity(ctx)
				require.NoError(t, err)
				require.NoError(t, repo.Close())
				scope.Accounts = append(scope.Accounts, initialScope.Accounts...)
				repo, err = ai.OpenProtectedRepository(ctx, dir, scope, m.domain, ai.RepositoryOptions{ExpectedSource: genesis.Source})
				require.NoError(t, err)
				current, err := repo.ProtectionIdentity(ctx)
				require.NoError(t, err)
				require.Equal(t, genesis.ScopeHash, current.ScopeHash)
				require.NotNil(t, current.Membership)
				require.ElementsMatch(t, scope.Accounts, current.Membership.Accounts)
			}
			defer repo.Close()
			if mode == "worker" {
				spec, err := m.spec(ctx, o.Scope.MountID)
				require.NoError(t, err)
				w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
				closeServer, err := m.serveWorker(w)
				require.NoError(t, err)
				defer closeServer()
			} else {
				require.NoError(t, s.Close())
			}
			before, err := repo.ProtectionIdentity(ctx)
			require.NoError(t, err)
			bound, err := m.bindAIHistoricalTarget(ctx, repo, original.ID, original.Revision, o)
			if mode == "unregistered" || mode == "wrong_source" || mode == "foreign_profile" {
				require.Error(t, err)
				after, e := repo.ProtectionIdentity(ctx)
				require.NoError(t, e)
				require.Equal(t, before, after)
				unchanged, e := repo.Task(ctx, original.ID)
				require.NoError(t, e)
				require.Equal(t, original, unchanged)
				return
			}
			require.NoError(t, err)
			require.Equal(t, original.Target, bound.Target)
			require.Equal(t, original.CycleID, bound.CycleID)
			require.Equal(t, original.State, bound.State)
			require.NotEmpty(t, bound.TargetBinding)
			require.Equal(t, o.Scope.ProfileID, bound.ActionTarget().ProfileID)
			require.Equal(t, "file_entry", bound.ActionTarget().Type)
			evidence, err := repo.Evidence(ctx, bound.ID)
			require.NoError(t, err)
			require.Equal(t, original, evidence.Archived[0])
			require.NotContains(t, strings.Join([]string{bound.Summary, bound.LastError}, " "), "original-object")
		})
	}
}
