package ai

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type ruleJobKey struct {
	mount model.MountID
	entry model.EntryID
	job   model.JobID
}

func ruleTargetKey(t model.AITarget) ruleJobKey {
	return ruleJobKey{t.MountID, t.EntryID, t.JobID}
}

// ResolveByConfirmedRules reconciles executor proof; it never grants execution,
// consumes calls or resets the original task's durable budgets.
func (r *Repository) ResolveByConfirmedRules(ctx context.Context, proofs []model.AIRuleResolution, scopes ...FailureScope) (ids []string, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	ids = []string{}
	confirmed := map[ruleJobKey]model.AIRuleResolution{}
	for _, p := range proofs {
		c := p.Candidate
		if p.FinalSnapshot != "" && c.MountID != "" && c.EntryID != "" && c.JobID != "" {
			confirmed[ruleJobKey{c.MountID, c.EntryID, c.JobID}] = p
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
			p, ok := confirmed[ruleTargetKey(t.Target)]
			if !ok || !matchesConfirmedRule(t, p, scopes) {
				return nil
			}
			old := t
			now := time.Now().UTC()
			applyConfirmedRule(&t, p, now)
			t.Revision++
			t.UpdatedAt = now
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

func matchesConfirmedRule(t Task, p model.AIRuleResolution, scopes []FailureScope) bool {
	if t.Failure != "unsupported_content" || t.State == "canceled" || t.State == "completed" || t.State == "resolved_by_followup" || t.State == "resolved_by_rule" || t.CancellationRequested || t.Target.NamespaceID != "" || t.Target.ConflictID != "" || t.Receipt != nil || t.Apply != nil || t.Recovery != nil {
		return false
	}
	if t.OwnerKey != "" && (len(scopes) != 1 || t.OriginalFailure == nil || wakeOwner(scopes[0], t.OriginalFailure.Target) != t.OwnerKey || p.Candidate.IdentityDigest != scopes[0].IdentityHash || p.Candidate.Generation != t.OriginalFailure.Generation) {
		return false
	}
	return t.Capture == nil || t.Capture.Expected.Generation == p.Candidate.Generation
}

func applyConfirmedRule(t *Task, p model.AIRuleResolution, now time.Time) {
	t.RuleResolvedFrom = t.State
	t.State = "resolved_by_rule"
	t.RuleResolution = &p
	if t.Wait != nil {
		w := *t.Wait
		w.ResumedAt = now
		t.WaitHistory = append(t.WaitHistory, w)
		t.Wait, t.ResumeState = nil, ""
	}
	t.Losses = append([]string(nil), p.Losses...)
}

// RetiredRuleReadback comes from an independently verified retirement seal for
// a Store in this repository's original StateDir.
type RetiredRuleReadback struct {
	Owner       model.HistoryProtectionRequest
	Resolutions []model.AIRuleResolution
}

// ResolveByRetiredRules consumes evidence only. Reading a bound task verifies
// its immutable original owner, and SaveTask fences a concurrent cancellation
// or changed input before the original row can become terminal.
func (r *Repository) ResolveByRetiredRules(ctx context.Context, readbacks []RetiredRuleReadback) (ids []string, err error) {
	if len(readbacks) == 0 {
		return nil, nil
	}
	if r.protection == nil {
		return nil, ErrRepositoryProtectionRequired
	}
	type receipt struct {
		proof model.AIRuleResolution
		scope FailureScope
		owner model.HistoryProtectionRequest
	}
	confirmed := map[ruleJobKey][]receipt{}
	for _, readback := range readbacks {
		o := readback.Owner
		scope := FailureScope{ConfigID: r.protection.scope.ConfigID, MountID: o.MountID, ProfileID: o.ProfileID, IdentityHash: o.IdentityHash}
		if err := r.checkFailureScope(scope); err != nil {
			return nil, err
		}
		for _, proof := range readback.Resolutions {
			c := proof.Candidate
			if c.MountID != o.MountID || c.IdentityDigest != o.IdentityHash || c.EntryID == "" || c.JobID == "" || c.Generation == 0 || proof.FinalSnapshot == "" {
				return nil, ErrEvidenceIntegrity
			}
			key := ruleJobKey{c.MountID, c.EntryID, c.JobID}
			confirmed[key] = append(confirmed[key], receipt{proof, scope, o})
		}
	}
	if len(confirmed) == 0 {
		return nil, nil
	}
	var candidates []string
	if err := r.view(ctx, func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("tasks")).ForEach(func(id, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var task struct {
				Target  model.AITarget `json:"target"`
				State   string         `json:"state"`
				Failure string         `json:"failure"`
			}
			if json.Unmarshal(raw, &task) == nil && task.Failure == "unsupported_content" && !terminal(task.State) && len(confirmed[ruleTargetKey(task.Target)]) != 0 {
				candidates = append(candidates, string(id))
			}
			return nil
		})
	}); err != nil {
		return nil, err
	}
	for _, id := range candidates {
		t, readErr := r.Task(ctx, id)
		if readErr != nil {
			err = errors.Join(err, readErr)
			continue
		}
		if terminal(t.State) {
			continue
		}
		var match *receipt
		for _, proof := range confirmed[ruleTargetKey(t.Target)] {
			target, o := t.ActionTarget(), proof.owner
			if target.Type != "file_entry" || target.ProfileID != o.ProfileID || ruleTargetKey(target) != ruleTargetKey(t.Target) ||
				t.OriginalFailure != nil && t.OriginalFailure.Target != t.Target || !matchesConfirmedRule(t, proof.proof, []FailureScope{proof.scope}) {
				continue
			}
			if t.targetBinding != nil {
				o.Fence = t.targetBinding.Owner.Fence
				if o != t.targetBinding.Owner {
					continue
				}
			}
			if !retiredRuleCaptureMatches(t.Capture, target, proof.proof.Candidate) {
				continue
			}
			if match != nil {
				match = nil // More than one original source could own this row.
				break
			}
			match = &proof
		}
		if match == nil {
			continue
		}
		applyConfirmedRule(&t, match.proof, time.Now().UTC())
		if _, saveErr := r.SaveTask(ctx, t); saveErr != nil {
			if !errors.Is(saveErr, ErrTaskChanged) {
				err = errors.Join(err, saveErr)
			}
			continue
		}
		ids = append(ids, id)
	}
	return ids, err
}

func retiredRuleCaptureMatches(c *model.AICapture, target model.AITarget, proof model.AIRuleRetryCandidate) bool {
	if c == nil {
		return true
	}
	if c.Expected.Target != target || c.Expected.IdentityDigest != proof.IdentityDigest {
		return false
	}
	for _, source := range c.Sources {
		if source.Ref == "local" && source.Complete && source.SHA256 != string(proof.Local) {
			return false
		}
	}
	return true
}
