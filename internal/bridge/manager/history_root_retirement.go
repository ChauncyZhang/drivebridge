package manager

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/history"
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
	last = ""
	validBundle := func(bundle model.AIBundleRef) bool {
		return evaluationHash(bundle.ID, 32) && bundle.CodecVersion == 1 && bundle.ProjectionVersion >= 1 && bundle.ProjectionVersion <= 3
	}
	for _, rule := range evidence.Rules {
		c := rule.Candidate
		if !validID(string(c.JobID)) || string(c.JobID) <= last || !validID(string(c.EntryID)) || !validID(string(rule.FinalSnapshot)) ||
			c.MountID != scope.MountID || c.IdentityDigest != scope.IdentityHash || c.Generation == 0 || !evaluationHash(string(c.Local), 32) ||
			!validBundle(c.To) || c.From != (model.AIBundleRef{}) && !validBundle(c.From) {
			return false
		}
		last = string(c.JobID)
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
			if len(proof.AI.Repairs)+len(proof.AI.Recoveries)+len(proof.AI.Rules) != 0 {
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
	if current == nil || !reflect.DeepEqual(recorded.Repairs, current.Repairs) || len(recorded.Recoveries) != len(current.Recoveries) ||
		!reflect.DeepEqual(recorded.Rules, current.Rules) {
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

type removalAccount struct {
	profile  model.ProfileID
	identity string
}

func removalAccountOf(owner ownership) removalAccount {
	return removalAccount{profile: owner.Scope.ProfileID, identity: owner.Scope.IdentityHash}
}

func removalHistoryTarget(owner ownership) historyMaintenanceTarget {
	return historyMaintenanceTarget{Profile: owner.Scope.ProfileID, Identity: owner.Scope.IdentityHash,
		StateDir: filepath.Dir(filepath.Dir(owner.Root))}
}

func (m *Manager) prepareRemovalAIProjection(ctx context.Context, owner ownership, roots []ownership) (historyAIProjection, error) {
	for _, candidate := range roots {
		if candidate.Scope.MountID != owner.Scope.MountID || removalAccountOf(candidate) != removalAccountOf(owner) {
			continue
		}
		path := filepath.Join(candidate.Root, "store.db")
		if err := platform.CheckNoSymlinks(path); err != nil {
			return historyAIProjection{}, err
		}
		if _, err := os.Lstat(path); err == nil {
			return m.prepareHistoryAIProjection(ctx, removalHistoryTarget(owner))
		} else if !os.IsNotExist(err) {
			return historyAIProjection{}, err
		}
	}
	return historyAIProjection{}, nil
}

func (m *Manager) recheckRemovalAIProjection(ctx context.Context, projection historyAIProjection) error {
	if projection.references == nil {
		return nil // Every original Store was absent and must still be absent in the audit.
	}
	return m.recheckHistoryAIProjection(ctx, projection)
}

func verifyAIRemovalArchive(ctx context.Context, r *history.Repository, handoffs []model.HistoryEvent) error {
	for _, expected := range handoffs {
		version, err := r.Version(ctx, expected.ID)
		expected.Archived = true
		if err != nil || aiRootDigest(expected) != aiRootDigest(version.Event) {
			return errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		for _, roles := range []struct {
			prefix string
			blobs  map[string]model.BlobID
			refs   map[string]history.Ref
		}{{"", expected.Bodies, version.Bodies}, {"media:", expected.Media, version.Media}} {
			for role, blob := range roles.blobs {
				if roles.refs[role].SHA256 != string(blob) {
					return ErrHistoryProtectionSnapshot
				}
				body, err := r.OpenBody(ctx, expected.ID, roles.prefix+role)
				if err != nil {
					return errors.Join(ErrHistoryProtectionSnapshot, err)
				}
				_, readErr := io.Copy(io.Discard, body)
				if err := errors.Join(readErr, body.Close()); err != nil {
					return errors.Join(ErrHistoryProtectionSnapshot, err)
				}
			}
		}
	}
	return nil
}

func (m *Manager) verifyRetiredAIRemoval(ctx context.Context, owner ownership, root historyRoot, projection historyAIProjection) error {
	if _, err := os.Lstat(filepath.Join(owner.Root, "store.db")); err != nil {
		if os.IsNotExist(err) {
			return nil // The original bytes were already removed after the seal.
		}
		return err
	}
	if projection.references == nil {
		return ErrHistoryProtectionSnapshot
	}
	handoffs, err := store.ReadAIRetirementHistory(ctx, owner.Root, owner.Scope, historyOwnerSnapshotRequest(owner, uuid.NewString(), root.Source), projection.references, projection.artifacts)
	if err != nil {
		return errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	if len(handoffs) == 0 {
		return nil
	}
	r, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	if err != nil {
		return errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	return verifyAIRemovalArchive(ctx, r, handoffs)
}
