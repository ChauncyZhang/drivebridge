package store

import (
	"context"
	"errors"
	"path"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// EvaluationFailure queries only the indexed sources of the prepared fixture.
// A closed source still identifies its own completed or pending original task.
func (s *Store) EvaluationFailure(ctx context.Context, req model.AIEvaluationFailureRequest) (match *model.AIFailure, err error) {
	dir, err := model.AIEvaluationMountedDirectory(req.ExecutionID)
	t := req.Target
	if err != nil || t.Type != "file_entry" || t.EntryID == "" || req.Generation == 0 {
		return nil, model.ErrUnsupportedContent
	}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		var scope Scope
		if err := get(tx, "meta", "scope", &scope); err != nil {
			return err
		}
		if t.MountID != scope.MountID || t.ProfileID != scope.ProfileID {
			return model.ErrIdentityChanged
		}
		e, _, live, err := aiFailureEntryTx(tx, t.EntryID)
		if err != nil {
			return err
		}
		if !live || e.Remote != dir+"/"+model.AIEvaluationFileName || e.CloudName != model.AIEvaluationFileName ||
			e.Kind != model.KindFile || e.Token == "" || e.FrozenBy != "" || e.MountID != scope.MountID || e.ProfileID != scope.ProfileID {
			return model.ErrIdentityChanged
		}
		parent, err := byPath(tx, dir)
		if err != nil {
			return err
		}
		_, _, parentLive, err := aiFailureEntryTx(tx, parent.ID)
		if err != nil {
			return err
		}
		if !parentLive || parent.Kind != model.KindFolder || parent.CloudName != path.Base(dir) || parent.Token == "" || parent.FrozenBy != "" ||
			parent.MountID != scope.MountID || parent.ProfileID != scope.ProfileID {
			return model.ErrIdentityChanged
		}
		if e.Generation < req.Generation {
			return nil // the prepared save has not taken place
		}
		if e.Generation-req.Generation > 1 {
			return model.ErrVersionChanged
		}
		bucket := tx.Bucket([]byte(aiFailureEntries)).Bucket([]byte(t.EntryID))
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(key, _ []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var state aiFailureState
			err := get(tx, aiFailureStates, string(key), &state)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			f := state.Fact
			if state.Schema != 1 {
				return ErrIntegrity
			}
			if f.Generation != req.Generation || f.Domain != "file" || f.Target.Type != "file_entry" || f.Target.EntryID != t.EntryID ||
				f.Target.MountID != t.MountID || f.Target.ProfileID != t.ProfileID ||
				req.RequireConflict && f.Target.ConflictID == "" ||
				t.JobID != "" && f.Target.JobID != t.JobID || t.ConflictID != "" && f.Target.ConflictID != t.ConflictID ||
				t.DiagnosticCycle != "" && f.Target.DiagnosticCycle != t.DiagnosticCycle {
				return nil
			}
			if f.EpisodeID == "" || f.EvidenceHash == "" || f.Seq == 0 || f.SourceBinding != aiFailureBinding(scope, f.Target, e) {
				return model.ErrVersionChanged
			}
			current, err := aiFailureFactTx(tx, string(key))
			if err != nil {
				return err
			}
			if state.Active && (current == nil || current.EvidenceHash != f.EvidenceHash) || !state.Active && current != nil {
				return model.ErrVersionChanged
			}
			if req.LocalSHA256 != "" {
				local, err := evaluationFailureLocalTx(tx, f)
				if err != nil {
					return err
				}
				if string(local) != req.LocalSHA256 {
					return model.ErrVersionChanged
				}
			}
			if match != nil {
				return model.ErrUnknownResult
			}
			match = &f
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if match != nil && req.LocalSHA256 != "" {
		if err := s.verifyResolutionBlob(ctx, model.BlobID(req.LocalSHA256)); err != nil {
			return nil, err
		}
	}
	return match, nil
}

func evaluationFailureLocalTx(tx *bolt.Tx, f model.AIFailure) (model.BlobID, error) {
	if id := f.Target.ConflictID; id != "" {
		var c model.Conflict
		if err := get(tx, "conflicts", string(id), &c); err != nil {
			return "", err
		}
		if c.ID != id || c.EntryID != f.Target.EntryID || c.Generation != f.Generation {
			return "", model.ErrVersionChanged
		}
		return c.Local, nil
	}
	j, err := jobTx(tx, f.Target.JobID)
	if err != nil {
		return "", err
	}
	if j.Job.ID != f.Target.JobID || j.Job.EntryID != f.Target.EntryID || j.Job.Generation != f.Generation {
		return "", model.ErrVersionChanged
	}
	return j.Job.Local, nil
}
