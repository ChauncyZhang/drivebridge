package ai

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type RepositoryHistoryRequest struct {
	Bootstrap RepositoryBootstrapRequest `json:"bootstrap"`
	Snapshot  RepositoryBootstrap        `json:"snapshot"`
	Account   RepositoryAccount          `json:"account"`
}

type RepositoryHistoryReferences struct {
	Snapshot   RepositoryBootstrap              `json:"snapshot"`
	Account    RepositoryAccount                `json:"account"`
	References []model.HistorySnapshotReference `json:"references"`
}

type RepositoryRevisionRequest struct {
	Bootstrap RepositoryBootstrapRequest `json:"bootstrap"`
	Snapshot  RepositoryBootstrap        `json:"snapshot"`
}

// CheckRepositoryRevision is the final transaction check for a fully checked
// read. It neither takes writer admission nor rescans the backup or artifacts.
func (r *Repository) CheckRepositoryRevision(ctx context.Context, req RepositoryRevisionRequest) error {
	if !ValidRepositoryBootstrap(req.Bootstrap, req.Snapshot) || req.Snapshot.ChargeInstallation == "" ||
		req.Bootstrap.Root != r.dir || r.fileIdentity != req.Snapshot.FileIdentity {
		return model.ErrIdentityChanged
	}
	if err := r.checkOriginalFile(); err != nil {
		return err
	}
	return r.db.View(func(tx *bolt.Tx) error {
		if r.protection != nil {
			if err := r.checkProtectionTx(tx); err != nil {
				return err
			}
		}
		header, _, err := bootstrapHeaderTx(ctx, tx, req.Bootstrap)
		if err != nil {
			return err
		}
		header.FileIdentity = r.fileIdentity
		if hashJSON(header) != hashJSON(req.Snapshot) {
			return model.ErrVersionChanged
		}
		return ctx.Err()
	})
}

func CheckOfflineRepositoryRevision(ctx context.Context, req RepositoryRevisionRequest) error {
	return readOriginalRepository(ctx, req.Bootstrap, func(r *Repository) error {
		return r.CheckRepositoryRevision(ctx, req)
	})
}

func RepositoryHistoryAccount(snapshot RepositoryBootstrap, account RepositoryAccount) bool {
	membership := snapshot.Membership
	if membership == nil {
		membership = snapshot.Scope
	}
	return membership != nil && slices.Contains(membership.Accounts, account)
}

func ValidRepositoryHistoryReferences(req RepositoryHistoryRequest, proof RepositoryHistoryReferences) bool {
	if proof.Account != req.Account || hashJSON(proof.Snapshot) != hashJSON(req.Snapshot) {
		return false
	}
	for i, ref := range proof.References {
		if !repositoryUUID(string(ref.MountID)) || !repositoryUUID(string(ref.EntryID)) || !repositoryUUID(string(ref.SnapshotID)) ||
			ref.Source != "" && !repositoryUUID(ref.Source) || i > 0 && compareHistoryReferences(proof.References[i-1], ref) >= 0 {
			return false
		}
	}
	return true
}

func compareHistoryReferences(a, b model.HistorySnapshotReference) int {
	return cmp.Or(cmp.Compare(a.MountID, b.MountID), cmp.Compare(a.EntryID, b.EntryID), cmp.Compare(a.SnapshotID, b.SnapshotID), cmp.Compare(a.Source, b.Source))
}

// HistorySnapshotReferences reads only typed snapshot IDs from the original
// task and rule evidence. The coordinator rechecks the exact repository
// revision while holding account exclusion before using these references.
func (r *Repository) HistorySnapshotReferences(ctx context.Context, req RepositoryHistoryRequest) (RepositoryHistoryReferences, error) {
	if !ValidRepositoryBootstrap(req.Bootstrap, req.Snapshot) || req.Snapshot.ChargeInstallation == "" ||
		!RepositoryHistoryAccount(req.Snapshot, req.Account) {
		return RepositoryHistoryReferences{}, model.ErrIdentityChanged
	}
	before, err := r.RepositoryBootstrap(ctx, req.Bootstrap)
	if err != nil {
		return RepositoryHistoryReferences{}, err
	}
	if hashJSON(before) != hashJSON(req.Snapshot) {
		return RepositoryHistoryReferences{}, model.ErrVersionChanged
	}
	var ids []string
	err = r.view(ctx, func(tx *bolt.Tx) error {
		tasks := tx.Bucket([]byte("tasks"))
		if tasks == nil || tx.Bucket([]byte("registry")) == nil {
			return ErrEvidenceIntegrity
		}
		return tasks.ForEach(func(id, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var header struct {
				ID     string         `json:"id"`
				Target model.AITarget `json:"target"`
			}
			if json.Unmarshal(raw, &header) != nil || header.ID != string(id) || !repositoryUUID(header.ID) {
				return ErrEvidenceIntegrity
			}
			if header.Target.ProfileID == "" || header.Target.ProfileID == req.Account.ProfileID {
				ids = append(ids, header.ID)
			}
			return nil
		})
	})
	if err != nil {
		return RepositoryHistoryReferences{}, err
	}
	refs := map[model.HistorySnapshotReference]bool{}
	for _, id := range ids {
		evidence, err := r.Evidence(ctx, id)
		if err != nil {
			return RepositoryHistoryReferences{}, err
		}
		owner := evidence.Current.ActionTarget()
		var source string
		if binding := evidence.Current.targetBinding; binding != nil {
			if binding.Owner.ProfileID != req.Account.ProfileID || binding.Owner.IdentityHash != req.Account.IdentityHash {
				continue
			}
			source = binding.Owner.ExpectedSource
		}
		collectTaskHistorySnapshots(refs, evidence.Current, owner, source)
		for _, task := range evidence.Archived {
			collectTaskHistorySnapshots(refs, task, owner, source)
		}
	}
	rules, err := r.Rules(ctx)
	if err != nil {
		return RepositoryHistoryReferences{}, err
	}
	for _, rule := range rules {
		collectRuleHistorySnapshots(refs, rule, "")
	}
	after, err := r.RepositoryBootstrap(ctx, req.Bootstrap)
	if err != nil {
		return RepositoryHistoryReferences{}, err
	}
	if hashJSON(after) != hashJSON(before) {
		return RepositoryHistoryReferences{}, model.ErrVersionChanged
	}
	proof := RepositoryHistoryReferences{Snapshot: after, Account: req.Account}
	for ref := range refs {
		proof.References = append(proof.References, ref)
	}
	slices.SortFunc(proof.References, compareHistoryReferences)
	if !ValidRepositoryHistoryReferences(req, proof) {
		return RepositoryHistoryReferences{}, ErrEvidenceIntegrity
	}
	return proof, nil
}

func collectTaskHistorySnapshots(refs map[model.HistorySnapshotReference]bool, task Task, owner model.AITarget, source string) {
	if task.Capture != nil {
		addHistorySnapshot(refs, owner.MountID, cmp.Or(task.Capture.Expected.Target.EntryID, owner.EntryID), task.Capture.RemoteSnapshot, source)
	}
	if task.Completed != nil {
		addHistorySnapshot(refs, owner.MountID, cmp.Or(task.Completed.Receipt.EntryID, owner.EntryID), task.Completed.FinalSnapshot, source)
	}
	if task.RuleResolution != nil {
		addHistorySnapshot(refs, task.RuleResolution.Candidate.MountID, task.RuleResolution.Candidate.EntryID, task.RuleResolution.FinalSnapshot, source)
	}
	if task.RecoveryCompletion != nil {
		addHistorySnapshot(refs, owner.MountID, owner.EntryID, task.RecoveryCompletion.SnapshotID, source)
	}
	for _, rule := range task.Rules {
		collectRuleHistorySnapshots(refs, rule, source)
	}
}

func collectRuleHistorySnapshots(refs map[model.HistorySnapshotReference]bool, rule model.AIRuleRecord, source string) {
	if r := rule.Evidence.Repair; r != nil {
		addHistorySnapshot(refs, rule.Rule.MountID, r.Receipt.EntryID, r.FinalSnapshot, source)
	}
	for _, evidence := range rule.Supporting {
		if r := evidence.Repair; r != nil {
			addHistorySnapshot(refs, rule.Rule.MountID, r.Receipt.EntryID, r.FinalSnapshot, source)
		}
	}
}

func addHistorySnapshot(refs map[model.HistorySnapshotReference]bool, mount model.MountID, entry model.EntryID, snapshot model.SnapshotID, source string) {
	if snapshot != "" {
		refs[model.HistorySnapshotReference{MountID: mount, EntryID: entry, SnapshotID: snapshot, Source: source}] = true
	}
}

func ReadRepositoryHistoryReferences(ctx context.Context, req RepositoryHistoryRequest) (out RepositoryHistoryReferences, err error) {
	err = readOriginalRepository(ctx, req.Bootstrap, func(r *Repository) error {
		if err := r.bindReadOnlyTaskProtection(ctx, req.Bootstrap, req.Snapshot); err != nil {
			return err
		}
		var readErr error
		out, readErr = r.HistorySnapshotReferences(ctx, req)
		return readErr
	})
	if err != nil {
		return RepositoryHistoryReferences{}, err
	}
	return out, nil
}
