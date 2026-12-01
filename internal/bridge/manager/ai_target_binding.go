package manager

import (
	"context"
	"errors"
	"path/filepath"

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

// reconcileAIHistoricalTargets reviews one durable page of original tasks. The
// store must belong to the original state directory. Current UI mount settings
// do not supply historical ownership, and publishing a binding never advances
// the task's state or admits it to the model.
func (m *Manager) reconcileAIHistoricalTargets(ctx context.Context, repo *ai.Repository, root string) error {
	return m.reconcileOriginalAITargets(ctx, repo, root, false)
}

func (m *Manager) reconcileOriginalAITargets(ctx context.Context, repo *ai.Repository, root string, retained bool) error {
	legacy := repo.MigratedLegacyState()
	if !legacy && !retained {
		return nil
	}
	owners, err := m.owners(ctx)
	if err != nil {
		return err
	}
	stateDir := filepath.Dir(filepath.Dir(root))
	byMount := map[model.MountID][]ownership{}
	for _, owner := range owners {
		if sameAIPath(filepath.Dir(filepath.Dir(owner.Root)), stateDir) {
			id := owner.Scope.MountID
			byMount[id] = append(byMount[id], owner)
		}
	}
	var page ai.HistoricalTaskScanPage
	if retained {
		page, err = repo.ScanRetainedTaskReceipts(ctx, 25)
	} else {
		page, err = repo.ScanHistoricalTasks(ctx, 25)
	}
	if err != nil {
		return err
	}
	var result error
	for _, task := range page.Observations {
		if err = ctx.Err(); err != nil {
			return errors.Join(result, err)
		}
		owners := byMount[task.Target.MountID]
		if task.TargetBinding != "" {
			result = errors.Join(result, repo.ReconcileBoundEntryQuotaAliases(ctx, task.TaskID, task.TaskRevision))
			if (task.HasApply || task.HasRecovery) && len(owners) <= 1 {
				var owner ownership
				if len(owners) == 1 {
					owner = owners[0]
				}
				result = errors.Join(result, m.observeOriginalAIReceipt(ctx, repo, task, owner, retained))
			}
			continue
		}
		if len(owners) != 1 || (task.Disposition != "waiting_binding" && !task.HasApply && !task.HasRecovery) {
			continue
		}
		bound, bindErr := m.bindAIHistoricalTarget(ctx, repo, task.TaskID, task.TaskRevision, owners[0])
		if bindErr == nil && (task.HasApply || task.HasRecovery) {
			task.TaskRevision = bound.Revision
			bindErr = m.observeOriginalAIReceipt(ctx, repo, task, owners[0], retained)
		}
		result = errors.Join(result, bindErr)
	}
	return result
}
