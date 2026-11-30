package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

var ErrEvidenceIntegrity = errors.New("AI evidence integrity check failed")

// TaskEvidence keeps the live disposition separate from immutable earlier
// inputs. Archived records are evidence, never permission to replay an action.
type TaskEvidence struct {
	Current   Task
	Archived  []Task
	Artifacts []string
}

type taskEvidenceArchive struct {
	SchemaVersion   int                    `json:"schema_version"`
	TaskID          string                 `json:"task_id"`
	TaskRevision    uint64                 `json:"task_revision"`
	Task            json.RawMessage        `json:"task"`
	Binding         *taskTargetBinding     `json:"target_binding,omitempty"`
	ConnectionProbe *connectionProbeRecord `json:"connection_probe,omitempty"`
}

type actionEvidenceOwner struct {
	ActionID  string `json:"action_id"`
	RequestID string `json:"request_id"`
}

// Evidence verifies original artifact hashes, schema and task/target bindings,
// then rechecks the live record. It does not infer completion from archival.
func (r *Repository) Evidence(ctx context.Context, id string) (out TaskEvidence, err error) {
	current, original, err := r.taskWithRaw(ctx, id)
	if err != nil {
		return out, err
	}
	if current.ID != id {
		return TaskEvidence{}, ErrEvidenceIntegrity
	}
	out, err = r.readTaskEvidence(ctx, current)
	if err != nil {
		return TaskEvidence{}, err
	}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		latest := tx.Bucket([]byte("tasks")).Get([]byte(id))
		if latest == nil {
			return ErrNotFound
		}
		if !bytes.Equal(original, latest) {
			return ErrTaskChanged
		}
		return nil
	})
	if err != nil {
		return TaskEvidence{}, err
	}
	return out, nil
}

func (r *Repository) readTaskEvidence(ctx context.Context, current Task) (out TaskEvidence, err error) {
	out.Current = current
	seen := map[string]bool{}
	actionArtifacts := map[string]actionEvidenceOwner{}
	if err := r.readActionEvidence(ctx, current, actionArtifacts, &out); err != nil {
		return TaskEvidence{}, err
	}
	previousRevision := current.Revision
	binding := current.TargetBinding
	for id := current.EvidenceArchive; id != ""; {
		if seen[id] {
			return TaskEvidence{}, ErrEvidenceIntegrity
		}
		seen[id] = true
		raw, err := r.Artifact(ctx, id)
		if err != nil {
			return TaskEvidence{}, errors.Join(ErrEvidenceIntegrity, err)
		}
		var record taskEvidenceArchive
		if err := json.Unmarshal(raw, &record); err != nil {
			return TaskEvidence{}, errors.Join(ErrEvidenceIntegrity, err)
		}
		var original Task
		if err := json.Unmarshal(record.Task, &original); err != nil {
			return TaskEvidence{}, errors.Join(ErrEvidenceIntegrity, err)
		}
		if record.SchemaVersion != 1 || record.TaskID != current.ID || original.ID != current.ID || record.TaskRevision != original.Revision || original.Revision > previousRevision || original.Target != current.Target {
			return TaskEvidence{}, ErrEvidenceIntegrity
		}
		// A bound task's archive must reach the exact historical binding.
		// Every later archived row must still use that binding and cycle.
		if id == binding {
			if record.Binding == nil || original.TargetBinding != "" || original.Revision >= previousRevision || original.CycleID != current.CycleID {
				return TaskEvidence{}, ErrEvidenceIntegrity
			}
			if err := r.validateTargetBinding(record.Binding, original.Target); err != nil {
				return TaskEvidence{}, errors.Join(ErrEvidenceIntegrity, err)
			}
			binding = ""
		} else if record.Binding != nil || original.TargetBinding != binding || (binding != "" && original.CycleID != current.CycleID) {
			return TaskEvidence{}, ErrEvidenceIntegrity
		}
		out.Archived = append(out.Archived, original)
		if record.ConnectionProbe != nil {
			if _, err := r.validateConnectionProbeRecord(record.ConnectionProbe, original); err != nil {
				return TaskEvidence{}, err
			}
		}
		out.Artifacts = append(out.Artifacts, id)
		if err := r.readActionEvidence(ctx, original, actionArtifacts, &out); err != nil {
			return TaskEvidence{}, err
		}
		previousRevision = original.Revision
		id = original.EvidenceArchive
	}
	if binding != "" {
		return TaskEvidence{}, ErrEvidenceIntegrity
	}
	return out, nil
}

func (r *Repository) readActionEvidence(ctx context.Context, task Task, seen map[string]actionEvidenceOwner, out *TaskEvidence) error {
	var recoveries map[string]model.AICompletedRecovery
	for _, result := range task.Previous {
		if result.Outcome == "completed" {
			if recoveries == nil {
				recoveries = make(map[string]model.AICompletedRecovery, len(task.RecoveryHistory))
				for _, proof := range task.RecoveryHistory {
					recoveries[proof.ActionID] = proof
				}
			}
			proof := recoveries[result.ActionID]
			if proof.Outcome != "completed" || !repositoryHash(proof.VerificationHash) || !retainedRecoveryEvidence(result, proof) {
				return ErrEvidenceIntegrity
			}
			continue
		}
		switch result.Outcome {
		case "not_admitted", "retired_unaccepted", retiredUnacceptedRecovery:
		default:
			if len(result.EvidenceRefs) != 0 {
				return ErrEvidenceIntegrity
			}
			continue
		}
		if result.ActionID == "" || len(result.EvidenceRefs) != 1 || !repositoryHash(result.EvidenceRefs[0]) {
			return ErrEvidenceIntegrity
		}
		id := result.EvidenceRefs[0]
		source, ok := seen[id]
		if !ok {
			raw, err := r.Artifact(ctx, id)
			if err != nil {
				return errors.Join(ErrEvidenceIntegrity, err)
			}
			if err := json.Unmarshal(raw, &source); err != nil {
				return errors.Join(ErrEvidenceIntegrity, err)
			}
			seen[id] = source
			out.Artifacts = append(out.Artifacts, id)
		}
		apply := source.ActionID == "" && source.RequestID == result.ActionID && result.Outcome != retiredUnacceptedRecovery
		recovery := source.RequestID == "" && source.ActionID == result.ActionID && result.Outcome != "retired_unaccepted"
		if !apply && !recovery {
			return ErrEvidenceIntegrity
		}
	}
	return nil
}

func durableTaskEvidence(t Task) bool {
	return t.EvidenceArchive != "" || t.OriginalFailure != nil || t.Resolution != nil || t.RuleResolution != nil || t.Apply != nil || t.Receipt != nil || t.Recovery != nil || t.Completed != nil || t.CompletedRecovery != nil || t.Capture != nil || t.Response != nil || len(t.Previous) > 0 || len(t.RecoveryHistory) > 0 || len(t.Rules) > 0
}

func needsTaskEvidenceArchive(t Task) bool {
	return t.EvidenceArchive == "" || t.Capture != nil || t.Apply != nil && t.Receipt != nil || t.Recovery != nil && t.CompletedRecovery != nil || t.Response != nil && (len(t.Response.Patches) > 0 || len(t.Response.Evidence) > 0)
}

// Preserve unknown metadata in both the immutable original and the compact
// task. Only these known heavy fields have a verified archive handoff.
func compactTaskEvidence(raw []byte, t Task, archive string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	delete(fields, "capture")
	if t.Receipt != nil {
		delete(fields, "apply")
	}
	if t.CompletedRecovery != nil {
		delete(fields, "recovery")
	}
	if t.Response != nil {
		var response map[string]json.RawMessage
		if err := json.Unmarshal(fields["response"], &response); err != nil {
			return nil, err
		}
		response["patches"], response["evidence_refs"] = json.RawMessage("null"), json.RawMessage("null")
		encoded, err := json.Marshal(response)
		if err != nil {
			return nil, err
		}
		fields["response"] = encoded
	}
	encoded, err := json.Marshal(archive)
	if err != nil {
		return nil, err
	}
	fields["evidence_archive"] = encoded
	return json.Marshal(fields)
}

func (r *Repository) prepareTaskEvidence(ctx context.Context, raw []byte, task Task) ([]byte, error) {
	id, err := r.archiveTaskEvidence(ctx, raw, task)
	if err != nil {
		return nil, err
	}
	return compactTaskEvidence(raw, task, id)
}

func (r *Repository) archiveTaskEvidence(ctx context.Context, raw []byte, task Task) (string, error) {
	// Never replace a broken parent with a fresh seemingly valid archive.
	if _, err := r.readTaskEvidence(ctx, task); err != nil {
		return "", err
	}
	record, err := json.Marshal(taskEvidenceArchive{SchemaVersion: 1, TaskID: task.ID, TaskRevision: task.Revision, Task: append(json.RawMessage(nil), raw...)})
	if err != nil {
		return "", err
	}
	id, err := r.PutArtifact(ctx, record)
	if err != nil {
		return "", err
	}
	// PutArtifact may reuse an earlier interrupted publication. Re-read the
	// actual immutable bytes before accepting the handoff into the task row.
	written, err := r.Artifact(ctx, id)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(record, written) {
		return "", ErrEvidenceIntegrity
	}
	return id, nil
}
