package ai

import (
	"context"
	"encoding/json"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
	"time"
)

// ResolveByConfirmedRules reconciles executor proof; it never grants execution,
// consumes calls or resets the original task's durable budgets.
func (r *Repository) ResolveByConfirmedRules(ctx context.Context, proofs []model.AIRuleResolution, scopes ...FailureScope) (ids []string, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	ids = []string{}
	type key struct {
		mount model.MountID
		entry model.EntryID
		job   model.JobID
	}
	confirmed := map[key]model.AIRuleResolution{}
	for _, p := range proofs {
		c := p.Candidate
		if p.FinalSnapshot != "" && c.MountID != "" && c.EntryID != "" && c.JobID != "" {
			confirmed[key{c.MountID, c.EntryID, c.JobID}] = p
		}
	}
	if len(confirmed) == 0 {
		return
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		type change struct{ before, after Task }
		updates := []change{}
		scanErr := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
			var t Task
			if er := json.Unmarshal(raw, &t); er != nil {
				return er
			}
			if t.Failure != "unsupported_content" || t.State == "canceled" || t.State == "completed" || t.State == "resolved_by_followup" || t.State == "resolved_by_rule" || t.CancellationRequested || t.Target.NamespaceID != "" || t.Target.ConflictID != "" || t.Receipt != nil || t.Apply != nil || t.Recovery != nil {
				return nil
			}
			p, ok := confirmed[key{t.Target.MountID, t.Target.EntryID, t.Target.JobID}]
			if !ok {
				return nil
			}
			if t.OwnerKey != "" && (len(scopes) != 1 || t.OriginalFailure == nil || wakeOwner(scopes[0], t.OriginalFailure.Target) != t.OwnerKey || p.Candidate.IdentityDigest != scopes[0].IdentityHash || p.Candidate.Generation != t.OriginalFailure.Generation) {
				return nil
			}
			if t.Capture != nil && t.Capture.Expected.Generation != p.Candidate.Generation {
				return nil
			}
			old := t
			t.RuleResolvedFrom = t.State
			t.State = "resolved_by_rule"
			t.RuleResolution = &p
			if t.Wait != nil {
				w := *t.Wait
				w.ResumedAt = time.Now().UTC()
				t.WaitHistory = append(t.WaitHistory, w)
				t.Wait, t.ResumeState = nil, ""
			}
			t.Revision++
			t.UpdatedAt = time.Now().UTC()
			t.Losses = append([]string(nil), p.Losses...)
			updates = append(updates, change{old, t})
			return nil
		})
		if scanErr != nil {
			return scanErr
		}
		for _, u := range updates {
			if er := indexTaskTx(tx, u.after, &u.before); er != nil {
				return er
			}
			if er := aiPut(tx, "tasks", u.after.ID, u.after); er != nil {
				return er
			}
			ids = append(ids, u.after.ID)
		}
		return nil
	})
	return
}
