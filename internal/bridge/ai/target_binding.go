package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type taskTargetBinding struct {
	taskRevision        uint64
	taskID              string
	cycleID             string
	artifact            string
	SchemaVersion       int                            `json:"schema_version"`
	RepositorySource    string                         `json:"repository_source"`
	RepositoryScopeHash string                         `json:"repository_scope_hash"`
	Owner               model.HistoryProtectionRequest `json:"owner"`
	Proof               model.AITargetOwnership        `json:"proof"`
}

// ActionTarget uses an actually loaded and verified immutable binding. Merely
// supplying a JSON hash does not change the execution target. The binding is
// historical ownership, not a current execution/budget authorization.
func (t Task) ActionTarget() model.AITarget {
	if t.targetBinding != nil && t.targetBinding.taskID == t.ID && t.targetBinding.cycleID == t.CycleID && t.targetBinding.artifact == t.TargetBinding && t.targetBinding.Proof.OriginalTarget == t.Target {
		return t.targetBinding.Proof.Target
	}
	return t.Target
}

func (r *Repository) validateTargetBinding(binding *taskTargetBinding, original model.AITarget) error {
	if r.protection == nil {
		return ErrRepositoryProtectionRequired
	}
	if binding == nil || binding.SchemaVersion != 1 || binding.RepositorySource != r.protection.source || binding.RepositoryScopeHash != hashJSON(r.protection.scope) {
		return ErrEvidenceIntegrity
	}
	o := binding.Owner
	if !filepath.IsAbs(o.Root) || filepath.Clean(o.Root) != o.Root || filepath.Base(o.Root) != string(original.MountID) || filepath.Base(filepath.Dir(o.Root)) != "mounts" || !repositoryHash(o.ScopeHash) || !repositoryUUID(o.ExpectedSource) || !repositoryUUID(o.Fence) || !model.ValidAITargetOwnership(model.AITargetOwnershipRequest{Owner: o, Target: original}, binding.Proof) {
		return ErrEvidenceIntegrity
	}
	return r.checkFailureScope(FailureScope{ConfigID: r.protection.scope.ConfigID, ProfileID: o.ProfileID, IdentityHash: o.IdentityHash, MountID: o.MountID})
}

func (r *Repository) loadTargetBinding(ctx context.Context, task *Task) error {
	raw, err := r.Artifact(ctx, task.TargetBinding)
	if err != nil {
		return errors.Join(ErrEvidenceIntegrity, err)
	}
	var record taskEvidenceArchive
	if json.Unmarshal(raw, &record) != nil || record.SchemaVersion != 1 || record.TaskID != task.ID || record.TaskRevision >= task.Revision {
		return ErrEvidenceIntegrity
	}
	var original Task
	if json.Unmarshal(record.Task, &original) != nil || original.ID != task.ID || original.Revision != record.TaskRevision || original.Target != task.Target || original.CycleID != task.CycleID {
		return ErrEvidenceIntegrity
	}
	if err = r.validateTargetBinding(record.Binding, task.Target); err != nil {
		return err
	}
	record.Binding.taskRevision = record.TaskRevision
	record.Binding.taskID, record.Binding.cycleID, record.Binding.artifact = task.ID, task.CycleID, task.TargetBinding
	task.targetBinding = record.Binding
	return nil
}

func taskTargetShapeMatches(t Task, target model.AITarget) bool {
	if target.Type == t.Target.Type && target.ProfileID == t.Target.ProfileID {
		return true
	}
	effective := t.ActionTarget()
	return t.targetBinding != nil && target.Type == effective.Type && target.ProfileID == effective.ProfileID
}

func sameTargetOwner(before *taskTargetBinding, req model.AITargetOwnershipRequest, proof model.AITargetOwnership) bool {
	return before != nil && before.Owner.Root == req.Owner.Root && before.Owner.ScopeHash == req.Owner.ScopeHash && before.Owner.ExpectedSource == req.Owner.ExpectedSource && before.Owner.ProfileID == req.Owner.ProfileID && before.Owner.IdentityHash == req.Owner.IdentityHash && before.Proof.OriginalTarget == proof.OriginalTarget && before.Proof.Target == proof.Target && before.Proof.ResourceHash == proof.ResourceHash
}

// BindTarget is called with a fresh authenticated original-owner fact while
// holding account admission outside manager/local locks. It archives the full
// original raw task, then CAS-publishes only the binding/evidence pointer and
// revision. It never makes an unresolved old target runnable or reserves quota.
func (r *Repository) BindTarget(ctx context.Context, id string, revision uint64, req model.AITargetOwnershipRequest, proof model.AITargetOwnership) (out Task, err error) {
	if r.protection == nil {
		return out, ErrRepositoryProtectionRequired
	}
	ctx, release, err := r.AdmitHistoryReferences(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	current, err := r.Task(ctx, id)
	if err != nil {
		return out, err
	}
	binding := &taskTargetBinding{SchemaVersion: 1, RepositorySource: r.protection.source, RepositoryScopeHash: hashJSON(r.protection.scope), Owner: req.Owner, Proof: proof}
	if req.Target != current.Target {
		return out, model.ErrIdentityChanged
	}
	if err = r.validateTargetBinding(binding, current.Target); err != nil {
		return out, err
	}
	if current.TargetBinding != "" {
		if revision != current.Revision && revision != current.targetBinding.taskRevision {
			return out, ErrTaskChanged
		}
		if !sameTargetOwner(current.targetBinding, req, proof) {
			return out, model.ErrIdentityChanged
		}
		return current, nil
	}
	if current.Revision != revision || current.Revision == ^uint64(0) {
		return out, ErrTaskChanged
	}
	var original []byte
	err = r.view(ctx, func(tx *bolt.Tx) error {
		original = append([]byte(nil), tx.Bucket([]byte("tasks")).Get([]byte(id))...)
		var t Task
		if json.Unmarshal(original, &t) != nil || hashJSON(t) != hashJSON(current) {
			return ErrTaskChanged
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	if _, err = r.readTaskEvidence(ctx, current); err != nil {
		return out, err
	}
	record, err := json.Marshal(taskEvidenceArchive{SchemaVersion: 1, TaskID: id, TaskRevision: current.Revision, Task: json.RawMessage(original), Binding: binding})
	if err != nil {
		return out, err
	}
	artifact, err := r.PutArtifact(ctx, record)
	if err != nil {
		return out, err
	}
	written, err := r.Artifact(ctx, artifact)
	if err != nil || !bytes.Equal(record, written) {
		return out, errors.Join(ErrEvidenceIntegrity, err)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(original, &fields) != nil {
		return out, ErrEvidenceIntegrity
	}
	fields["target_binding"], _ = json.Marshal(artifact)
	fields["evidence_archive"], _ = json.Marshal(artifact)
	fields["revision"], _ = json.Marshal(current.Revision + 1)
	published, err := json.Marshal(fields)
	if err != nil {
		return out, err
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		if !bytes.Equal(original, tx.Bucket([]byte("tasks")).Get([]byte(id))) {
			return ErrTaskChanged
		}
		current.TargetBinding = artifact
		if err := r.recordOriginalEntryQuotaAliasTx(tx, current, proof.ResourceHash); err != nil {
			return err
		}
		return tx.Bucket([]byte("tasks")).Put([]byte(id), published)
	})
	if err != nil {
		return out, err
	}
	return r.Task(ctx, id)
}

func (r *Repository) attachTargetBindings(ctx context.Context, tasks []Task) error {
	for i, task := range tasks {
		if task.TargetBinding == "" {
			continue
		}
		latest, err := r.Task(ctx, task.ID)
		if err != nil {
			return err
		}
		if latest.Revision != task.Revision || latest.TargetBinding != task.TargetBinding {
			return ErrTaskChanged
		}
		tasks[i] = latest
	}
	return nil
}
