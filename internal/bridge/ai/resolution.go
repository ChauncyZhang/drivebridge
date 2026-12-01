package ai

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type ResolutionProof struct {
	Scope        FailureScope              `json:"scope"`
	TaskID       string                    `json:"task_id"`
	TaskRevision uint64                    `json:"task_revision"`
	OwnerKey     string                    `json:"owner_key"`
	CycleID      string                    `json:"cycle_id"`
	Result       model.AIFailureResolution `json:"result"`
}

// Claim only a bounded, fairly rotated batch. Auxiliary checkpoints do not
// increment the task revision or invalidate a concurrent processor's CAS.
func (r *Repository) ResolutionCandidates(ctx context.Context, scope FailureScope, now time.Time, limit int) (out []Task, err error) {
	return r.claimReadOnlyChecks(ctx, now, limit, "", func(t Task) bool {
		if t.OriginalFailure == nil || t.OriginalFailure.SourceBinding == "" || t.CancellationRequested || t.Apply != nil || t.Recovery != nil && !originalResolutionRead(t) || t.Receipt != nil || t.OwnerKey == "" || wakeOwner(scope, t.OriginalFailure.Target) != t.OwnerKey {
			return false
		}
		switch t.State {
		case "verifying_recovery":
			if !originalResolutionRead(t) {
				return false
			}
		case "waiting_worker":
			if !originalResolutionRead(t) || t.ResumeState != "verifying_recovery" {
				return false
			}
		case "waiting_recheck", "stopped", "stale", "waiting_condition":
		default:
			return false
		}
		return resolutionGenerationMatches(t, *t.OriginalFailure)
	})
}

func originalResolutionRead(t Task) bool {
	return readonlyRefreshIntent(t) || originalNamespaceObservationIntent(t)
}

func resolutionGenerationMatches(t Task, f model.AIFailure) bool {
	if t.Capture == nil || t.Capture.Expected.Generation == f.Generation {
		return true
	}
	current := t.Capture.Expected
	return f.Target.Type == "namespace_op" && f.Target.EntryID == "" && f.Generation == 0 && f.Target.NamespaceID != "" && current.Target.NamespaceID == f.Target.NamespaceID && current.Target.MountID == f.Target.MountID && current.Target.EntryID != "" && current.Generation != 0 && t.Capture.Kind == model.KindFolder
}

func (r *Repository) claimReadOnlyChecks(ctx context.Context, now time.Time, limit int, prefix string, eligible func(Task) bool) (out []Task, err error) {
	out = []Task{}
	if err = ctx.Err(); err != nil {
		return
	}
	if limit < 1 || limit > 100 {
		return out, ErrFailurePage
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		type candidate struct {
			task Task
			due  time.Time
		}
		var candidates []candidate
		if err := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var t Task
			if err := json.Unmarshal(raw, &t); err != nil {
				return err
			}
			if !eligible(t) {
				return nil
			}
			var due time.Time
			if err := aiGet(tx, "resolution_checks", prefix+t.ID, &due); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if !due.After(now) {
				candidates = append(candidates, candidate{t, due})
			}
			return nil
		}); err != nil {
			return err
		}
		sort.Slice(candidates, func(i, j int) bool {
			if !candidates[i].due.Equal(candidates[j].due) {
				return candidates[i].due.Before(candidates[j].due)
			}
			if !candidates[i].task.CreatedAt.Equal(candidates[j].task.CreatedAt) {
				return candidates[i].task.CreatedAt.Before(candidates[j].task.CreatedAt)
			}
			return candidates[i].task.ID < candidates[j].task.ID
		})
		for _, c := range candidates[:min(limit, len(candidates))] {
			if err := aiPut(tx, "resolution_checks", prefix+c.task.ID, now.Add(30*time.Second).UTC()); err != nil {
				return err
			}
			out = append(out, c.task)
		}
		return nil
	})
	return
}

func matchesResolution(t Task, p ResolutionProof) bool {
	f, result := p.Result.Failure, p.Result
	if t.CancellationRequested || t.State == "canceled" || t.State == "completed" || t.State == "resolved_by_rule" || t.State == "resolved_by_followup" || t.Apply != nil || t.Recovery != nil && !originalResolutionRead(t) || t.Receipt != nil || t.OriginalFailure == nil {
		return false
	}
	if p.TaskID != t.ID || p.TaskRevision != t.Revision || p.CycleID != t.CycleID || p.OwnerKey == "" || p.OwnerKey != t.OwnerKey || wakeOwner(p.Scope, f.Target) != t.OwnerKey || f.EpisodeID != t.EpisodeID || hashJSON(*t.OriginalFailure) != hashJSON(f) {
		return false
	}
	if result.SchemaVersion != 1 || f.SourceBinding == "" || result.IdentityHash != p.Scope.IdentityHash || result.VerifiedAt.IsZero() || result.VerifiedAt.Before(f.Failure.At) || result.AfterEvidenceHash == "" || result.ProofHash != result.Digest() {
		return false
	}
	if !resolutionGenerationMatches(t, f) {
		return false
	}
	switch f.Target.Type {
	case "file_entry":
		return result.FinalSnapshot != "" && (result.Kind == "job_f3" && f.Target.JobID != "" || result.Kind == "ai_followup_f3")
	case "directory_entry":
		return result.Kind == "directory_observation"
	case "namespace_op":
		return result.Kind == "namespace_confirmation"
	}
	return false
}

// Only authenticated original-owner evidence may close an old failure. A
// removed inventory row, accepted action or model assertion is not a proof.
func (r *Repository) ResolveByProofs(ctx context.Context, proofs []ResolutionProof, now time.Time) (ids []string, err error) {
	ids = []string{}
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		for _, p := range proofs {
			if err := ctx.Err(); err != nil {
				return err
			}
			var t Task
			if err := aiGet(tx, "tasks", p.TaskID, &t); err != nil {
				return err
			}
			if !matchesResolution(t, p) {
				continue
			}
			old := t
			t.ResolvedFrom, t.State, t.Resolution = t.State, "resolved_by_followup", &p
			if t.Wait != nil {
				w := *t.Wait
				w.ResumedAt = now.UTC()
				t.WaitHistory = append(t.WaitHistory, w)
			}
			t.Wait, t.ResumeState, t.NextAt = nil, "", time.Time{}
			t.Revision++
			t.UpdatedAt = now.UTC()
			if err := indexTaskTx(tx, t, &old); err != nil {
				return err
			}
			if err := aiPut(tx, "tasks", t.ID, t); err != nil {
				return err
			}
			// A later episode/source has its own row and cannot be hidden by
			// this completion. Retain the original failure and cursor history.
			var updates []struct {
				key string
				row FailureIntake
			}
			if err := tx.Bucket([]byte("failure_intake")).ForEach(func(key, raw []byte) error {
				var row FailureIntake
				if err := json.Unmarshal(raw, &row); err != nil {
					return err
				}
				if row.TaskID == t.ID && row.OwnerKey == p.OwnerKey && row.Failure.EpisodeID == t.EpisodeID {
					row.Current = false
					updates = append(updates, struct {
						key string
						row FailureIntake
					}{string(key), row})
				}
				return nil
			}); err != nil {
				return err
			}
			for _, u := range updates {
				if err := aiPut(tx, "failure_intake", u.key, u.row); err != nil {
					return err
				}
			}
			ids = append(ids, t.ID)
		}
		return nil
	})
	return
}
