package manager

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/auth"
)

func (m *Manager) activateNativeChargeRoots(ctx context.Context) error {
	discovery, err := m.knownAIRootCandidates(ctx)
	if err != nil {
		return err
	}
	roster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return err
	}
	if !roster.Present {
		return ErrAIRootRosterIntegrity
	}
	for _, root := range roster.Roots {
		current, err := m.observeRetainedAIRoot(ctx, root)
		if err != nil {
			return err
		}
		candidate := AIRootCandidate{ConfigFile: root.ConfigFile, Root: root.Root}
		n := slices.IndexFunc(discovery.Roots, func(x AIRootCandidate) bool {
			return sameAIPath(candidate.ConfigFile, x.ConfigFile) && sameAIPath(candidate.Root, x.Root)
		})
		if n >= 0 {
			candidate = discovery.Roots[n]
		}
		if current.Header.ChargeInstallation != "" {
			if current.Header.ChargeInstallation != roster.Instance {
				return ErrAIRootRosterIntegrity
			}
			if _, err = m.registerAIChargeMember(ctx, candidate, current.Header); err != nil {
				return err
			}
			continue
		}
		if !current.Offline {
			// An older process still owns its original file. Never replace a
			// live writer or treat its read-only endpoint as quota admission.
			return ai.ErrRepositoryProtectionRequired
		}
		snapshot := current.Header
		if snapshot.Scope == nil {
			for {
				state, err := m.scanAIRepositoryRoot(ctx, candidate, 500)
				if err != nil {
					return err
				}
				if state.Scan.Exhausted {
					snapshot = state.Seal.Snapshot
					break
				}
			}
		}
		scope := chargeScopeForOriginal(candidate, snapshot)
		repo, err := ai.OpenProtectedRepository(ctx, candidate.Root, scope, m.domain,
			ai.RepositoryOptions{ExpectedBootstrap: &snapshot, ChargeInstallation: roster.Instance})
		if err != nil {
			return err
		}
		request := ai.RepositoryBootstrapRequest{Root: candidate.Root, ConfigID: scope.ConfigID, Fence: uuid.NewString()}
		header, err := repo.RepositoryBootstrap(ctx, request)
		if err = errors.Join(err, repo.Close()); err != nil {
			return err
		}
		if _, err = m.registerAIChargeMember(ctx, candidate, header); err != nil {
			return err
		}
	}
	return nil
}

func chargeScopeForOriginal(candidate AIRootCandidate, header ai.RepositoryBootstrap) ai.RepositoryScope {
	if header.Membership != nil {
		return *header.Membership
	}
	if header.Scope != nil {
		return *header.Scope
	}
	scope := ai.RepositoryScope{ConfigID: hashConfig(candidate.ConfigFile)}
	seen := map[ai.RepositoryAccount]bool{}
	for _, hint := range candidate.AccountHints {
		account := ai.RepositoryAccount{ProfileID: hint.ProfileID, IdentityHash: hint.IdentityHash}
		if !seen[account] {
			seen[account] = true
			scope.Accounts = append(scope.Accounts, account)
		}
	}
	return scope
}

func (m *Manager) checkLiveChargeProtocol(ctx context.Context, observed aiRepositoryBootstrapSnapshot) error {
	roster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return err
	}
	if observed.Offline || !roster.Present || observed.Header.ChargeInstallation != roster.Instance {
		return ai.ErrRepositoryProtectionRequired
	}
	return nil
}

// Auth reference inventory proves the profile and account pair. Current
// config fields, alone, cannot grow the durable membership.
func (m *Manager) verifiedAIChargeScope(ctx context.Context, scope ai.RepositoryScope) (ai.RepositoryScope, error) {
	refs, err := auth.ReadReferenceInventory(ctx, m.domain)
	if err != nil {
		return ai.RepositoryScope{}, err
	}
	scope.Accounts = slices.Clone(scope.Accounts)
	disabled := map[ai.RepositoryAccount]bool{}
	for _, ref := range refs.References {
		if !sameAIPath(ref.ConfigFile, m.ConfigFile()) {
			continue
		}
		pair := ai.RepositoryAccount{ProfileID: ref.ProfileID, IdentityHash: ref.IdentityHash}
		if ref.Disabled {
			disabled[pair] = true
		} else if !slices.Contains(scope.Accounts, pair) {
			scope.Accounts = append(scope.Accounts, pair)
		}
	}
	owners, err := m.owners(ctx)
	if err != nil {
		return ai.RepositoryScope{}, err
	}
	unverified := map[ownership]bool{}
	for _, owner := range owners {
		pair := ai.RepositoryAccount{ProfileID: owner.Scope.ProfileID, IdentityHash: owner.Scope.IdentityHash}
		if !disabled[pair] && !slices.Contains(scope.Accounts, pair) {
			unverified[owner] = true
		}
	}
	if len(unverified) == 0 {
		return scope, nil
	}
	inventory, err := m.observeHistoryRootCatalogues(ctx)
	if err != nil {
		return ai.RepositoryScope{}, err
	}
	for _, catalogue := range inventory.Catalogues {
		for _, root := range catalogue.Catalogue.Roots {
			if !unverified[root.Owner] || root.State != "ready" || !validID(root.Source) {
				continue
			}
			pair := ai.RepositoryAccount{ProfileID: root.Owner.Scope.ProfileID, IdentityHash: root.Owner.Scope.IdentityHash}
			if !slices.Contains(scope.Accounts, pair) {
				scope.Accounts = append(scope.Accounts, pair)
			}
		}
	}
	return scope, nil
}

func retainsAIChargeMembership(before, after ai.RepositoryBootstrap) bool {
	if before.Scope == nil {
		return true
	}
	if after.Scope == nil || after.MembershipRevision < before.MembershipRevision {
		return false
	}
	if after.MembershipRevision == before.MembershipRevision {
		return after.MembershipHash == before.MembershipHash
	}
	latest := chargeScopeForOriginal(AIRootCandidate{}, before)
	next := chargeScopeForOriginal(AIRootCandidate{}, after)
	for _, account := range latest.Accounts {
		if !slices.Contains(next.Accounts, account) {
			return false
		}
	}
	return true
}
