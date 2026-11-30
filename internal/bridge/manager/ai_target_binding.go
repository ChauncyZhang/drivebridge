package manager

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

// bindAIHistoricalTarget accepts no model-supplied ownership fact. It verifies
// the original durable root/source membership and obtains a fresh authenticated
// observation before the repository's original-row CAS. This is reference
// ownership only; dispatch still needs original quota and execution admission.
func (m *Manager) bindAIHistoricalTarget(ctx context.Context, repo *ai.Repository, id string, revision uint64, owner ownership) (out ai.Task, err error) {
	ctx, release, err := repo.AdmitHistoryReferences(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	header, err := repo.ProtectionIdentity(ctx)
	if err != nil {
		return out, err
	}
	scope := header.Scope
	if header.Membership != nil {
		scope = *header.Membership
	}
	account := false
	for _, a := range scope.Accounts {
		if a.ProfileID == owner.Scope.ProfileID && a.IdentityHash == owner.Scope.IdentityHash {
			account = true
			break
		}
	}
	if !account || scope.ConfigID != hashConfig(owner.ConfigFile) {
		return out, model.ErrIdentityChanged
	}
	if err = validateInstallationOwner(owner); err != nil {
		return out, err
	}
	task, err := repo.Task(ctx, id)
	if err != nil {
		return out, err
	}
	if task.Target.MountID != owner.Scope.MountID {
		return out, model.ErrIdentityChanged
	}
	roots, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
	if err != nil {
		return out, errors.Join(ErrAITargetOwnershipUnavailable, err)
	}
	source := ""
	for _, root := range roots.Roots {
		if root.Owner == owner && root.State == "ready" {
			source = root.Source
			break
		}
	}
	if !validID(source) {
		return out, errors.Join(ErrAITargetOwnershipUnavailable, ErrPending)
	}
	req := model.AITargetOwnershipRequest{Owner: historyOwnerSnapshotRequest(owner, uuid.NewString(), source), Target: task.Target}
	fact, err := m.resolveAITargetOwner(ctx, owner, req)
	if err != nil {
		return out, err
	}
	return repo.BindTarget(ctx, id, revision, req, fact.Proof)
}
