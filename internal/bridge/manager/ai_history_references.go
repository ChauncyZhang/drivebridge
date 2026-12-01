package manager

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

type historyAIProjection struct {
	rosterHead      string
	discoveryDigest string
	absent          []string
	owners          []historyAIProjectionOwner
	references      map[model.HistorySnapshotReference]bool
	artifacts       map[model.HistoryArtifactReference]bool
}

type historyAIProjectionOwner struct {
	root     AIRootInventoryState
	request  ai.RepositoryBootstrapRequest
	observed aiRepositoryBootstrapSnapshot
}

// Prepare outside the publication barrier. The serialized candidate contains
// only IDs, even if the source tasks have large archived content or plans.
func (m *Manager) prepareHistoryAIProjection(ctx context.Context, target historyMaintenanceTarget) (historyAIProjection, error) {
	roster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return historyAIProjection{}, err
	}
	discovery, err := m.knownAIRootCandidates(ctx)
	if err != nil {
		return historyAIProjection{}, err
	}
	out := historyAIProjection{rosterHead: roster.Head, discoveryDigest: aiRootDigest(discovery),
		references: map[model.HistorySnapshotReference]bool{}, artifacts: map[model.HistoryArtifactReference]bool{}}
	account := ai.RepositoryAccount{ProfileID: target.Profile, IdentityHash: target.Identity}
	byRoot := make(map[string]AIRootInventoryState, len(roster.Roots))
	for _, root := range roster.Roots {
		byRoot[aiRosterRootKey(root.ConfigFile, root.Root)] = root
	}
	current := filepath.Join(target.StateDir, "ai", hashConfig(m.ConfigFile()))
	foundCurrent := false
	for _, candidate := range discovery.Roots {
		root, exists := byRoot[aiRosterRootKey(candidate.ConfigFile, candidate.Root)]
		knownAccount := exists && ai.RepositoryHistoryAccount(root.Header, account)
		claimedAccount := false
		for _, hint := range candidate.AccountHints {
			claimedAccount = claimedAccount || hint.ProfileID == target.Profile && hint.IdentityHash == target.Identity
		}
		if !knownAccount && !claimedAccount && !sameAIPath(candidate.ConfigFile, m.ConfigFile()) {
			continue
		}
		foundCurrent = foundCurrent || sameAIPath(candidate.Root, current)
		if !exists {
			if candidate.State != "missing" && candidate.State != "empty" {
				return historyAIProjection{}, ErrAIRootRosterIntegrity
			}
			out.absent = append(out.absent, candidate.Root)
			continue
		}
		observed, err := m.observeRetainedAIRoot(ctx, root)
		if err != nil {
			return historyAIProjection{}, err
		}
		if observed.Header.ChargeInstallation != roster.Instance || observed.Header.ChargeInstallation == "" {
			return historyAIProjection{}, ErrAIRootRosterIntegrity
		}
		request := ai.RepositoryBootstrapRequest{Root: root.Root, ConfigID: hashConfig(root.ConfigFile),
			Fence: observed.Header.Fence, ExpectedSource: root.Source}
		out.owners = append(out.owners, historyAIProjectionOwner{root: root, request: request, observed: observed})
		if !ai.RepositoryHistoryAccount(observed.Header, account) {
			if (claimedAccount || len(candidate.AccountHints) == 0) && observed.Header.HasTasks {
				return historyAIProjection{}, ErrAIRootRosterIntegrity
			}
			continue
		}
		req := ai.RepositoryHistoryRequest{Bootstrap: request, Snapshot: observed.Header, Account: account}
		var projection ai.RepositoryHistoryReferences
		if observed.Offline {
			projection, err = ai.ReadRepositoryHistoryReferences(ctx, req)
		} else {
			err = callRetainedAI(ctx, root, observed, "/bootstrap/history-references", req, &projection)
		}
		if err != nil || !ai.ValidRepositoryHistoryReferences(req, projection) {
			return historyAIProjection{}, errors.Join(ErrAIRootRosterIntegrity, err)
		}
		for _, ref := range projection.References {
			out.references[ref] = true
		}
		for _, ref := range projection.Artifacts {
			out.artifacts[ref] = true
		}
	}
	if !foundCurrent {
		state, err := aiRootState(current)
		if err != nil || state != "missing" && state != "empty" {
			return historyAIProjection{}, errors.Join(ErrAIRootRosterIntegrity, err)
		}
		out.absent = append(out.absent, current)
	}
	return out, nil
}

// The caller holds the account publication barrier, so protected writes cannot
// change the verified inputs again until history publication is finished.
func (m *Manager) recheckHistoryAIProjection(ctx context.Context, p historyAIProjection) error {
	roster, err := m.readAIRootRoster(ctx)
	if err != nil || roster.Head != p.rosterHead {
		return errors.Join(ErrInstanceChanged, err)
	}
	discovery, err := m.knownAIRootCandidates(ctx)
	if err != nil || aiRootDigest(discovery) != p.discoveryDigest {
		return errors.Join(ErrInstanceChanged, err)
	}
	for _, root := range p.absent {
		state, err := aiRootState(root)
		if err != nil || state != "missing" && state != "empty" {
			return errors.Join(ErrInstanceChanged, err)
		}
	}
	for _, prior := range p.owners {
		request := ai.RepositoryRevisionRequest{Bootstrap: prior.request, Snapshot: prior.observed.Header}
		if prior.observed.Offline {
			err = ai.CheckOfflineRepositoryRevision(ctx, request)
		} else {
			err = callRetainedAI(ctx, prior.root, prior.observed, "/bootstrap/history-revision", request, nil)
			if err == nil {
				err = ai.VerifyRepositoryFileIdentity(prior.root.Root, prior.observed.Header.FileIdentity)
			}
		}
		if err != nil {
			return errors.Join(ErrInstanceChanged, err)
		}
	}
	return nil
}
