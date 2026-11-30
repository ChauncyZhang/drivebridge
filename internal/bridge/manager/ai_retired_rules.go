package manager

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/rclone/rclone/internal/bridge/ai"
)

func (m *Manager) reconcileRetiredRuleReadback(ctx context.Context, repo *ai.Repository) ([]string, error) {
	ctx, release, err := repo.AdmitHistoryReferences(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	header, err := repo.ProtectionIdentity(ctx)
	if errors.Is(err, ai.ErrRepositoryProtectionRequired) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	scope := header.Scope
	if header.Membership != nil {
		scope = *header.Membership
	}
	if scope.ConfigID != hashConfig(m.ConfigFile()) {
		return nil, ErrInstanceChanged
	}
	stateDir := filepath.Dir(filepath.Dir(header.Root))
	var readbacks []ai.RetiredRuleReadback
	var unavailable error
	for _, account := range scope.Accounts {
		catalogue, err := m.historyRootSnapshot(ctx, account.IdentityHash)
		if err != nil {
			if !errors.Is(err, ErrHistoryProtectionSnapshot) ||
				!historyRootMetadataAbsent(m.historyRootCataloguePath(account.IdentityHash)) ||
				!historyRootMetadataAbsent(m.historyRootLineagePath(account.IdentityHash)) {
				unavailable = errors.Join(unavailable, err)
			}
			continue
		}
		for _, root := range catalogue.Roots {
			o := root.Owner
			if root.State != "retired" || root.Retirement == nil || root.Retirement.AI == nil || len(root.Retirement.AI.Rules) == 0 ||
				o.Scope.ProfileID != account.ProfileID || !sameAIPath(o.ConfigFile, m.ConfigFile()) ||
				!sameAIPath(filepath.Dir(filepath.Dir(o.Root)), stateDir) {
				continue
			}
			// A seal is written only after independently verifying the exact
			// archived bodies. An interrupted removal may still own its Store.
			fence := root.Retirement.Fence
			protection, err := m.historyMaintenanceRootProof(ctx, fence, []historyRoot{root})
			if err != nil {
				unavailable = errors.Join(unavailable, err)
				continue
			}
			if len(protection.Versions) == 0 {
				unavailable = errors.Join(unavailable, ErrHistoryProtectionSnapshot)
				continue
			}
			readbacks = append(readbacks, ai.RetiredRuleReadback{
				Owner:       historyOwnerSnapshotRequest(o, fence, root.Source),
				Resolutions: root.Retirement.AI.Rules,
			})
		}
	}
	ids, err := repo.ResolveByRetiredRules(ctx, readbacks)
	return ids, errors.Join(unavailable, err)
}
