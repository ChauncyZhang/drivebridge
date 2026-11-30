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

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func validHistoryRootRetirement(root historyRoot) bool {
	proof := root.Retirement
	if proof == nil || !validHistoryOwnerSnapshot(historyOwnerSnapshotRequest(root.Owner, proof.Fence, root.Source), *proof) ||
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
	if err != nil || !validHistoryOwnerSnapshot(req, proof) {
		return errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	if root.State == "retired" {
		if proof.Revision < root.Retirement.Revision || !reflect.DeepEqual(root.Retirement.Protection, proof.Protection) {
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
