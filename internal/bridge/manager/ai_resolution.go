package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

func (m *Manager) AIFailureResolution(ctx context.Context, original model.AIFailure) (out model.AIFailureResolution, err error) {
	spec, err := m.spec(ctx, original.Target.MountID)
	if err != nil {
		return out, err
	}
	if original.Target.ProfileID != spec.Profile.ID {
		return out, ErrInstanceChanged
	}
	if err := m.call(ctx, original.Target.MountID, "/ai/failure-resolution", original, &out); err != nil {
		return out, err
	}
	before, _ := json.Marshal(original)
	returned, _ := json.Marshal(out.Failure)
	if out.SchemaVersion != 1 || out.IdentityHash != spec.Profile.IdentityHash || !bytes.Equal(before, returned) || out.ProofHash != out.Digest() {
		return model.AIFailureResolution{}, ErrInstanceChanged
	}
	return out, nil
}

// Independent readback also runs with model work disabled. These probes never
// resume a canceled task or admit a cloud mutation and are bounded per scan.
func (m *Manager) reconcileAIFailureProofs(ctx context.Context, repo *ai.Repository, scope ai.FailureScope, now time.Time, runners []*ai.Runner) error {
	tasks, err := repo.ResolutionCandidates(ctx, scope, now, 8)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if ctx.Err() != nil {
			return nil
		}
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		result, err := m.AIFailureResolution(callCtx, *t.OriginalFailure)
		cancel()
		if err != nil {
			continue // Missing/unknown/old-protocol evidence never closes a task.
		}
		proof := ai.ResolutionProof{Scope: scope, TaskID: t.ID, TaskRevision: t.Revision, OwnerKey: t.OwnerKey, CycleID: t.CycleID, Result: result}
		ids, err := repo.ResolveByProofs(ctx, []ai.ResolutionProof{proof}, now)
		if err != nil {
			return err
		}
		cancelAIPlanning(runners, ids)
	}
	return nil
}
