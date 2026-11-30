package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func validHistoryRootRetirement(root historyRoot) bool {
	proof := root.Retirement
	if proof == nil || !validHistoryOwnerSnapshot(historyOwnerSnapshotRequest(root.Owner, proof.Fence, root.Source), proof.HistoryProtectionSnapshot) ||
		!validID(proof.Fence) {
		return false
	}
	var previous uint64
	for _, id := range proof.Protection.Versions {
		source, suffix, found := strings.Cut(id, ":")
		seq, err := strconv.ParseUint(suffix, 10, 64)
		if !found || source != root.Source || err != nil || seq == 0 || seq > proof.Protection.Acknowledged ||
			strconv.FormatUint(seq, 10) != suffix || seq <= previous {
			return false
		}
		previous = seq
	}
	if proof.AI != nil {
		return validRetiredAI(root.Owner.Scope, *proof.AI)
	}
	return true
}

func validRetiredAI(scope store.Scope, evidence model.AIRetirementEvidence) bool {
	matches := func(target model.AITarget) bool {
		return target.MountID == scope.MountID && (target.ProfileID == "" || target.ProfileID == scope.ProfileID)
	}
	last := ""
	for _, row := range evidence.Repairs {
		req, proof := row.Request, row.Proof
		if !validID(req.RequestID) || req.RequestID <= last || !matches(req.Expected.Target) ||
			req.Expected.IdentityDigest != scope.IdentityHash || !ai.ApplyCompletionMatches(req, proof) {
			return false
		}
		last = req.RequestID
	}
	last = ""
	for _, row := range evidence.Recoveries {
		req := row.Request
		if !validID(req.ActionID) || req.ActionID <= last || !matches(req.Expected.Target) || !ai.RecoveryReceiptMatches(req, row.Proof) ||
			row.TargetCompletion != nil && !ai.RetiredRecoveryCompletionMatches(req, *row.TargetCompletion) {
			return false
		}
		last = req.ActionID
	}
	return true
}

// All current and historical aliases are authoritative. A journal owner may
// relinquish a root only when no other config owns that physical Store.
func historyRemovalMember(c historyRootCatalogue, owner ownership) (historyRoot, error) {
	var found historyRoot
	for _, member := range c.Roots {
		if member.Owner.Root != owner.Root {
			continue
		}
		if member.Owner.Scope != owner.Scope {
			return found, model.ErrIdentityChanged
		}
		if member.Owner != owner {
			return found, ErrPending
		}
		found = member
	}
	return found, nil
}

func (m *Manager) historyRemovalRoot(ctx context.Context, owner ownership) (historyRoot, error) {
	c, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
	if errors.Is(err, ErrHistoryProtectionSnapshot) &&
		historyRootMetadataAbsent(m.historyRootCataloguePath(owner.Scope.IdentityHash)) &&
		historyRootMetadataAbsent(m.historyRootLineagePath(owner.Scope.IdentityHash)) {
		owners, ownerErr := m.recordedHistoryRootOwners(ctx, owner.Scope.IdentityHash)
		if ownerErr != nil || len(owners) != 0 {
			return historyRoot{}, errors.Join(err, ownerErr)
		}
		_, present, receiptErr := readHistoryRootSourceReceipt(owner)
		if receiptErr != nil || present {
			return historyRoot{}, errors.Join(err, receiptErr)
		}
		return historyRoot{}, nil
	}
	if err != nil {
		return historyRoot{}, err
	}
	return historyRemovalMember(c, owner)
}

func (m *Manager) checkHistoryRootRemoval(ctx context.Context, owner ownership) error {
	root, err := m.historyRemovalRoot(ctx, owner)
	if err != nil {
		return err
	}
	if root.State == "retired" {
		return ErrHistoryProtectionSnapshot
	}
	if root.State == "ready" {
		db := filepath.Join(owner.Root, "store.db")
		if err := platform.CheckNoSymlinks(db); err != nil {
			return err
		}
		if _, err := os.Lstat(db); err != nil {
			return errors.Join(ErrHistoryProtectionSnapshot, err)
		}
	}
	return nil
}

// The removal journal still owns the original runtime lock. Publish the exact
// final protection into the mirrored checkpoint chain before deleting any
// ownership marker or bytes. A retry always uses the same terminal proof.
func (m *Manager) retireRemovedHistoryRoot(ctx context.Context, owner ownership) error {
	root, err := m.historyRemovalRoot(ctx, owner)
	if err != nil {
		return err
	}
	db := filepath.Join(owner.Root, "store.db")
	if err := platform.CheckNoSymlinks(db); err != nil {
		return err
	}
	_, err = os.Lstat(db)
	if os.IsNotExist(err) {
		switch {
		case root.State == "retired":
			return nil
		case root.State == "" || root.State == "pending" && root.InitialAbsent:
			return auditUninitializedRemoval(owner)
		default:
			return errors.Join(ErrHistoryProtectionSnapshot, err)
		}
	}
	if err != nil {
		return err
	}
	if root.State != "ready" && root.State != "retired" {
		return ErrHistoryProtectionSnapshot
	}
	req := historyOwnerSnapshotRequest(owner, uuid.NewString(), root.Source)
	proof, err := store.ReadHistoryRetirementSnapshot(ctx, owner.Root, owner.Scope, req)
	if err != nil || !validHistoryOwnerSnapshot(req, proof.HistoryProtectionSnapshot) {
		return errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	if root.State == "retired" {
		if proof.Revision < root.Retirement.Revision || !reflect.DeepEqual(root.Retirement.Protection, proof.Protection) {
			return ErrHistoryProtectionSnapshot
		}
		recorded := root.Retirement.AI
		if recorded == nil {
			if len(proof.AI.Repairs)+len(proof.AI.Recoveries) != 0 {
				return ErrHistoryProtectionSnapshot
			}
		} else if !sameRetiredAI(recorded, proof.AI) {
			return ErrHistoryProtectionSnapshot
		}
		return nil
	}
	retired := root
	retired.State, retired.Retirement = "retired", &proof
	if !validHistoryRootRetirement(retired) {
		return ErrHistoryProtectionSnapshot
	}
	_, err = m.withHistoryRoots(ctx, owner.Scope.IdentityHash, false, func(c *historyRootCatalogue) (bool, error) {
		current, err := historyRemovalMember(*c, owner)
		if err != nil {
			return false, err
		}
		if !reflect.DeepEqual(current, root) {
			return false, ErrHistoryProtectionSnapshot
		}
		for i := range c.Roots {
			if c.Roots[i].Owner == owner {
				c.Roots[i] = retired
				return true, nil
			}
		}
		return false, ErrHistoryProtectionSnapshot
	})
	return err
}

// Earlier retirement seals preserved the action receipt but omitted final
// target evidence. Do not rewrite such seals during cleanup, while still
// requiring any final evidence already committed to match exactly.
func sameRetiredAI(recorded, current *model.AIRetirementEvidence) bool {
	if current == nil || !reflect.DeepEqual(recorded.Repairs, current.Repairs) || len(recorded.Recoveries) != len(current.Recoveries) {
		return false
	}
	for i, before := range recorded.Recoveries {
		after := current.Recoveries[i]
		if before.TargetCompletion == nil {
			after.TargetCompletion = nil
		}
		if !reflect.DeepEqual(before, after) {
			return false
		}
	}
	return true
}
