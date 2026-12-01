package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

type historyMaintenanceTarget struct {
	Profile  model.ProfileID
	Identity string
	StateDir string
}

func (m *Manager) historyMaintenanceBinding(c config.Config, profile model.ProfileID) (historyMaintenanceTarget, model.HistoryPolicy, error) {
	paths, err := m.paths(c)
	if err != nil {
		return historyMaintenanceTarget{}, model.HistoryPolicy{}, err
	}
	for _, p := range c.Profiles {
		if p.ID != profile {
			continue
		}
		if p.IdentityHash == "" {
			return historyMaintenanceTarget{}, model.HistoryPolicy{}, model.ErrIdentityChanged
		}
		policy := model.DefaultHistoryPolicy()
		if p.History != nil {
			policy = *p.History
		}
		if !policy.Valid() {
			return historyMaintenanceTarget{}, model.HistoryPolicy{}, ErrConfig
		}
		return historyMaintenanceTarget{Profile: profile, Identity: p.IdentityHash, StateDir: paths.StateDir}, policy, nil
	}
	return historyMaintenanceTarget{}, model.HistoryPolicy{}, ErrConfig
}

// The release remains owned by the operation until it finishes reviewing or
// publishing the catalogue. Configuration writers cannot replace the policy or
// state root between the proof and an authorized switch.
func (m *Manager) acquireHistoryMaintenanceSnapshot(ctx context.Context, target historyMaintenanceTarget) (history.RetentionPolicy, func(), error) {
	projection, err := m.prepareHistoryAIProjection(ctx, target)
	if err != nil {
		return history.RetentionPolicy{}, nil, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	return m.acquireHistoryMaintenanceWithAI(ctx, target, projection)
}

func (m *Manager) acquireHistoryMaintenanceWithAI(ctx context.Context, target historyMaintenanceTarget, projection historyAIProjection) (history.RetentionPolicy, func(), error) {
	ctx, releaseAccount, err := platform.AdmitHistoryProtection(ctx, m.domain, target.Identity, false)
	if err != nil {
		return history.RetentionPolicy{}, nil, err
	}
	unlockConfig, err := m.configWriterLock(ctx)
	if err != nil {
		releaseAccount()
		return history.RetentionPolicy{}, nil, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	release := func() {
		unlockConfig()
		releaseAccount()
	}
	policy, err := m.collectHistoryMaintenanceSnapshot(ctx, target)
	if err == nil {
		err = m.recheckHistoryAIProjection(ctx, projection)
	}
	if err != nil {
		release()
		return history.RetentionPolicy{}, nil, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	policy.AISnapshots = projection.references
	policy.AIArtifacts = projection.artifacts
	return policy, release, nil
}

func (m *Manager) collectHistoryMaintenanceSnapshot(ctx context.Context, target historyMaintenanceTarget) (history.RetentionPolicy, error) {
	c, err := m.LoadConfig(ctx)
	if err != nil {
		return history.RetentionPolicy{}, err
	}
	current, policy, err := m.historyMaintenanceBinding(c, target.Profile)
	if err != nil || current != target {
		return history.RetentionPolicy{}, errors.Join(model.ErrIdentityChanged, err)
	}
	roster, err := m.historyRootSnapshot(ctx, target.Identity)
	if err != nil {
		name := m.historyRootCataloguePath(target.Identity)
		lineage := m.historyRootLineagePath(target.Identity)
		if !errors.Is(err, ErrHistoryProtectionSnapshot) || !historyRootMetadataAbsent(name) || !historyRootMetadataAbsent(lineage) {
			return history.RetentionPolicy{}, err
		}
		owners, ownerErr := m.recordedHistoryRootOwners(ctx, target.Identity)
		if ownerErr != nil || len(owners) != 0 {
			return history.RetentionPolicy{}, errors.Join(err, ownerErr)
		}
	}
	groups := map[string][]historyRoot{}
	var ordered []string
	for _, member := range roster.Roots {
		if member.Owner.Scope.ProfileID != target.Profile {
			continue
		}
		root := member.Owner.Root
		if len(groups[root]) == 0 {
			ordered = append(ordered, root)
		}
		groups[root] = append(groups[root], member)
	}
	if err := m.checkConfiguredMaintenanceRoots(c, target, groups); err != nil {
		return history.RetentionPolicy{}, err
	}
	fence := uuid.NewString()
	result := history.RetentionPolicy{Now: time.Now().UTC(), Keep: time.Duration(policy.KeepDays) * 24 * time.Hour,
		MinimumVersions: policy.MinimumVersions, MaxBytes: policy.MaxBytes,
		Acknowledged: map[string]uint64{}, Protected: map[string]bool{}}
	for _, root := range ordered {
		if err := ctx.Err(); err != nil {
			return history.RetentionPolicy{}, err
		}
		proof, err := m.historyMaintenanceRootProof(ctx, fence, groups[root])
		if err != nil {
			return history.RetentionPolicy{}, err
		}
		if proof.Source == "" {
			continue
		}
		if _, duplicate := result.Acknowledged[proof.Source]; duplicate {
			return history.RetentionPolicy{}, ErrConfig
		}
		result.Acknowledged[proof.Source] = proof.Acknowledged
		for _, id := range proof.Versions {
			source, suffix, found := strings.Cut(id, ":")
			seq, err := strconv.ParseUint(suffix, 10, 64)
			if !found || source != proof.Source || err != nil || seq == 0 || strconv.FormatUint(seq, 10) != suffix {
				return history.RetentionPolicy{}, ErrConfig
			}
			result.Protected[id] = true
		}
	}
	return result, nil
}

func (m *Manager) checkConfiguredMaintenanceRoots(c config.Config, target historyMaintenanceTarget, groups map[string][]historyRoot) error {
	paths, err := m.paths(c)
	if err != nil {
		return err
	}
	remotes := map[model.RemoteID]model.Remote{}
	for _, remote := range c.Remotes {
		if remote.ProfileID == target.Profile {
			remotes[remote.ID] = remote
		}
	}
	for _, mount := range c.Mounts {
		remote, ok := remotes[mount.RemoteID]
		if !ok {
			continue
		}
		root, err := paths.MountPaths(mount.ID)
		if err != nil {
			return err
		}
		if members := groups[root.Root]; len(members) > 0 {
			want := store.Scope{ProfileID: target.Profile, IdentityHash: target.Identity,
				MountID: mount.ID, RemoteID: remote.ID, FolderToken: remote.FolderToken}
			if members[0].Owner.Scope != want {
				return model.ErrIdentityChanged
			}
			continue
		}
		if err := platform.CheckNoSymlinks(root.Root); err != nil {
			return err
		}
		if _, err := os.Lstat(root.Root); !os.IsNotExist(err) {
			return errors.Join(ErrHistoryProtectionSnapshot, err)
		}
	}
	return nil
}

func (m *Manager) historyMaintenanceRootProof(ctx context.Context, fence string, members []historyRoot) (model.HistoryProtection, error) {
	if len(members) == 1 && members[0].State == "retired" {
		root := members[0]
		if !validHistoryRootRetirement(root) {
			return model.HistoryProtection{}, ErrHistoryProtectionSnapshot
		}
		db := filepath.Join(root.Owner.Root, "store.db")
		if err := platform.CheckNoSymlinks(db); err != nil {
			return model.HistoryProtection{}, err
		}
		if _, err := os.Lstat(db); !os.IsNotExist(err) {
			return model.HistoryProtection{}, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		return root.Retirement.Protection, nil
	}
	var unavailable error
	for _, member := range members {
		if member.State != "ready" {
			continue
		}
		release, err := m.lockHistoryAliases(ctx, member.Owner, members)
		if err != nil {
			unavailable = errors.Join(unavailable, err)
			continue
		}
		proof, err := m.snapshotHistoryOwner(ctx, member.Owner, historyOwnerSnapshotRequest(member.Owner, fence, member.Source))
		release()
		if err == nil {
			return proof.Snapshot.Protection, nil
		}
		unavailable = errors.Join(unavailable, err)
	}
	if unavailable != nil {
		return model.HistoryProtection{}, unavailable
	}
	// An unstarted root may be skipped only with its original absence in the
	// committed roster and no evidence that a Store was subsequently exposed.
	for _, member := range members {
		if member.State != "pending" || !member.InitialAbsent {
			return model.HistoryProtection{}, ErrHistoryProtectionSnapshot
		}
	}
	root := members[0].Owner
	db := filepath.Join(root.Root, "store.db")
	if err := platform.CheckNoSymlinks(db); err != nil {
		return model.HistoryProtection{}, err
	}
	if _, err := os.Lstat(db); !os.IsNotExist(err) {
		return model.HistoryProtection{}, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	if _, present, err := readHistoryRootSourceReceipt(root); err != nil || present {
		return model.HistoryProtection{}, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	return model.HistoryProtection{}, nil
}
