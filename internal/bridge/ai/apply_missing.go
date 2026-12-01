package ai

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func absentApplyIntent(t Task) bool {
	r := t.Apply
	if r == nil || t.Receipt != nil || t.Recovery != nil || t.Capture == nil || t.Response == nil || r.Expected != t.Capture.Expected || uuid.Validate(r.RequestID) != nil || uuid.Validate(r.ValidationID) != nil || r.Expected.IdentityDigest == "" || r.Expected.Target.NamespaceID != "" || r.Expected.Target.Type == "namespace_op" || !taskTargetShapeMatches(t, r.Expected.Target) || r.Expected.Target.MountID != t.Target.MountID || r.Expected.Target.EntryID != t.Target.EntryID || t.Target.JobID != "" && r.Expected.Target.JobID != t.Target.JobID || t.Target.ConflictID != "" && r.Expected.Target.ConflictID != t.Target.ConflictID || t.Response.Kind != "merge" && t.Response.Kind != "convert" {
		return false
	}
	for _, hash := range []string{r.Expected.InputHash, r.CandidateHash} {
		b, err := hex.DecodeString(hash)
		if err != nil || len(b) != 32 || hex.EncodeToString(b) != hash {
			return false
		}
	}
	return true
}

// Only explicit worker absence enters this path. Reusing a proposal still
// requires full validation against a fresh capture before any new admission.
// An unknown/accepted application is never replaced here.
func (p *Pipeline) recheckAbsentApply(ctx context.Context, t Task, s config.AISettings) (Task, bool, error) {
	if !absentApplyIntent(t) {
		return t, false, nil
	}
	r := *t.Apply
	fresh, err := p.Worker.CaptureAI(ctx, r.Expected.Target)
	if err != nil || fresh.Expected.Target != r.Expected.Target || fresh.Expected.Generation != r.Expected.Generation || fresh.Expected.IdentityDigest != r.Expected.IdentityDigest || fresh.Expected.PolicyRevision != s.PolicyRevision || fresh.Kind != t.Capture.Kind {
		return t, false, nil
	}
	input, err := hex.DecodeString(fresh.Expected.InputHash)
	if err != nil || len(input) != 32 || hex.EncodeToString(input) != fresh.Expected.InputHash {
		return t, false, nil
	}
	if until := RetryAfterDeadline(fresh.Failure); time.Now().Before(until) {
		t.NextAt, t.LastError = until, "original_apply_cooldown"
		return t, true, nil
	}
	if !fresh.PreCreate && !fresh.RemoteFresh || fresh.Failure.Outcome == "dispatched_unconfirmed" {
		return t, false, nil
	}
	outcome := "not_admitted"
	if p.RetireAbsentApply != nil {
		if err := p.RetireAbsentApply(ctx, r); err != nil {
			return t, false, nil
		}
		outcome = "retired_unaccepted"
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return t, true, err
	}
	id, err := p.Repository.PutArtifact(ctx, raw)
	if err != nil {
		return t, true, err
	}
	t.Previous = append(t.Previous, model.AIActionResult{ActionID: r.RequestID, Outcome: outcome, EvidenceRefs: []string{id}})
	t.Capture, t.Apply, t.Receipt, t.Completed = &fresh, nil, nil, nil
	t.State, t.LastError = "validating", "undelivered_apply_revalidated"
	return t, true, nil
}
