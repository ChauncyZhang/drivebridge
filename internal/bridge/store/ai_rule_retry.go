package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
	"strings"
	"time"
)

const ruleRetryPrefix = "ai_rule_retry:"

func ruleRetryKey(c model.AIRuleRetryCandidate) string {
	raw, _ := json.Marshal(c)
	h := sha256.Sum256(raw)
	return ruleRetryPrefix + hex.EncodeToString(h[:])
}
func (s *Store) ruleRetryCandidateTx(tx *bolt.Tx, r jobRecord) (c model.AIRuleRetryCandidate, ok bool, err error) {
	if r.Job.State != model.StatusBlocked || r.ErrorCode != "unsupported_content" || r.LocalReceipt || r.HumanResolution || r.ResolutionOrigin != "" {
		return
	}
	if r.Online != nil {
		if cancelPause(r.Online.PausedReason) || time.Now().Before(r.Online.NotBefore) {
			return
		}
		if f := r.Online.Last; f != nil && f.Outcome != "" && f.Outcome != "unknown" && f.Outcome != "not_dispatched" {
			return
		}
	}
	proven, er := aiJobNotDispatchedTx(tx, r.Job.ID)
	if er != nil {
		return c, false, er
	}
	if !proven {
		return
	}
	en, er := entryTx(tx, r.Job.EntryID)
	if er != nil {
		return c, false, er
	}
	if en.Kind != model.KindDocx || en.Local != r.Job.Local || en.MountID != s.scope.MountID {
		return
	}
	var m Metadata
	if er = get(tx, "metadata", string(en.ID), &m); er != nil {
		return c, false, er
	}
	if m.Tombstone {
		return
	}
	hasConflict := false
	if er = each[model.Conflict](tx, "conflicts", func(v model.Conflict) error {
		if v.EntryID == en.ID && !v.Resolved {
			hasConflict = true
		}
		return nil
	}); er != nil {
		return c, false, er
	}
	if hasConflict {
		return
	}
	var to model.AIBundleRef
	for _, scope := range []model.EntryID{en.ID, ""} {
		er = get(tx, "meta", "ai_active:"+string(scope), &to)
		if errors.Is(er, ErrNotFound) {
			continue
		}
		if er != nil {
			return c, false, er
		}
		break
	}
	if to.ID == "" || to == r.Job.Bundle {
		return
	}
	found, revoked := false, false
	if er = each[model.AIRuleRecord](tx, "ai_rules", func(rec model.AIRuleRecord) error {
		if rec.Bundle == to {
			if rec.Quarantined {
				revoked = true
			}
			if rec.Rule.Kind == "format" && rec.Rule.MountID == en.MountID && rec.Rule.NodeKind == "docx" && (rec.Rule.EntryID == "" || rec.Rule.EntryID == en.ID) {
				found = true
			}
		}
		return nil
	}); er != nil {
		return c, false, er
	}
	if !found || revoked {
		return
	}
	c = model.AIRuleRetryCandidate{JobID: r.Job.ID, EntryID: en.ID, MountID: en.MountID, Generation: en.Generation, Local: en.Local, IdentityDigest: s.scope.IdentityHash, From: r.Job.Bundle, To: to}
	if tx.Bucket([]byte("meta")).Get([]byte(ruleRetryKey(c))) != nil {
		return c, false, nil
	}
	return c, true, nil
}
func (s *Store) AIRuleRetryCandidates(ctx context.Context, limit int, excluded ...model.EntryID) (out []model.AIRuleRetryCandidate, err error) {
	out = []model.AIRuleRetryCandidate{}
	skip := map[model.EntryID]bool{}
	for _, id := range excluded {
		skip[id] = true
	}
	if limit < 1 || limit > 64 {
		limit = 16
	}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		return each[jobRecord](tx, "jobs", func(r jobRecord) error {
			if len(out) >= limit || skip[r.Job.EntryID] {
				return nil
			}
			c, ok, er := s.ruleRetryCandidateTx(tx, r)
			if er != nil {
				return er
			}
			if ok {
				out = append(out, c)
			}
			return nil
		})
	})
	return
}
func (s *Store) finishAIRuleRetry(ctx context.Context, c model.AIRuleRetryCandidate, accepted bool, reason string, losses []string) error {
	if !accepted && reason != "unsupported_result" && reason != "content_not_preserved" && reason != "manual_rules_changed" {
		return ErrIntegrity
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, err := jobTx(tx, c.JobID)
		if err != nil {
			return err
		}
		fresh, ok, err := s.ruleRetryCandidateTx(tx, r)
		if err != nil {
			return err
		}
		if !ok || fresh != c {
			return model.ErrVersionChanged
		}
		rec := model.AIRuleRetryRecord{Candidate: c, Accepted: accepted, Reason: reason, OriginalError: r.ErrorCode, OriginalDiagnostic: r.Diagnostic, OriginalOnline: r.Online, Losses: append([]string(nil), losses...), At: time.Now().UTC()}
		if accepted {

			if c.From.ID != "" {
				if err = s.pinAIBundleTx(tx, ruleRetryKey(c)+":original", c.From); err != nil {
					return err
				}
			}
			// The original immutable job pin remains evidence of the saved semantics.
			// The adopted execution artifact gets a separate immutable audit owner.
			if err = s.pinAIBundleTx(tx, ruleRetryKey(c), c.To); err != nil {
				return err
			}
			r.ResolutionOrigin = "learned_rule"
			r.Job.Bundle = c.To
			r.Job.State = model.StatusQueued
			r.ErrorCode = ""
			r.ResumeState = ""
			r.Diagnostic = nil
			if err = saveJob(tx, r); err != nil {
				return err
			}
			en, er := entryTx(tx, c.EntryID)
			if er != nil {
				return er
			}
			en.Status = model.StatusQueued
			if er = saveEntry(tx, en); er != nil {
				return er
			}
		}
		if err := put(tx, "meta", ruleRetryKey(c), rec); err != nil {
			return err
		}
		if accepted {
			return put(tx, "meta", "ai_rule_retry_job:"+string(c.JobID), ruleRetryKey(c))
		}
		return nil
	})
}
func (s *Store) AcceptAIRuleRetry(ctx context.Context, c model.AIRuleRetryCandidate, losses []string) error {
	return s.finishAIRuleRetry(ctx, c, true, "confirmed_rule", losses)
}
func (s *Store) RejectAIRuleRetry(ctx context.Context, c model.AIRuleRetryCandidate, reason string) error {
	return s.finishAIRuleRetry(ctx, c, false, reason, nil)
}
func (s *Store) AIRuleResolutions(ctx context.Context) (out []model.AIRuleResolution, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		out, err = s.confirmedAIRuleResolutionsTx(ctx, tx)
		return err
	})
	return
}

func (s *Store) confirmedAIRuleResolutionsTx(ctx context.Context, tx *bolt.Tx) ([]model.AIRuleResolution, error) {
	out := []model.AIRuleResolution{}
	meta := tx.Bucket([]byte("meta"))
	if meta == nil {
		return nil, ErrIntegrity
	}
	cursor := meta.Cursor()
	for k, v := cursor.Seek([]byte(ruleRetryPrefix)); k != nil && strings.HasPrefix(string(k), ruleRetryPrefix); k, v = cursor.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var rec model.AIRuleRetryRecord
		if er := json.Unmarshal(v, &rec); er != nil {
			return nil, er
		}
		if !rec.Accepted {
			continue
		}
		if rec.Candidate.MountID != s.scope.MountID || rec.Candidate.IdentityDigest != s.scope.IdentityHash {
			continue
		}
		j, er := jobTx(tx, rec.Candidate.JobID)
		snapshot := rec.FinalSnapshot
		if errors.Is(er, ErrNotFound) {
			if snapshot == "" {
				continue
			}
		} else {
			if er != nil {
				return nil, er
			}
			if j.Superseded || j.Job.State != model.StatusSynced || j.ConfirmedSnapshot == "" || j.Job.Generation != rec.Candidate.Generation || j.Job.Local != rec.Candidate.Local || j.Job.Bundle != rec.Candidate.To || j.Job.EntryID != rec.Candidate.EntryID {
				continue
			}
			if snapshot == "" {
				snapshot = j.ConfirmedSnapshot
			}
		}
		out = append(out, model.AIRuleResolution{Candidate: rec.Candidate, FinalSnapshot: snapshot, Losses: rec.Losses})
	}
	return out, nil
}

// Accepted work survives a crash between atomic requeue and scheduler admission.
func (s *Store) AIRuleRetryAdmissions(ctx context.Context) (out []model.Job, err error) {
	out = []model.Job{}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		cursor := tx.Bucket([]byte("meta")).Cursor()
		for k, v := cursor.Seek([]byte(ruleRetryPrefix)); k != nil && strings.HasPrefix(string(k), ruleRetryPrefix); k, v = cursor.Next() {
			var rec model.AIRuleRetryRecord
			if er := json.Unmarshal(v, &rec); er != nil {
				return er
			}
			if !rec.Accepted {
				continue
			}
			j, er := jobTx(tx, rec.Candidate.JobID)
			if errors.Is(er, ErrNotFound) {
				continue
			}
			if er != nil {
				return er
			}
			if j.Superseded || j.Job.Bundle != rec.Candidate.To || j.Job.Local != rec.Candidate.Local || j.Job.Generation != rec.Candidate.Generation {
				continue
			}
			switch j.Job.State {
			case model.StatusQueued, model.StatusMerging, model.StatusUploading, model.StatusAwaitingVerification:
				out = append(out, j.Job)
			}
		}
		return nil
	})
	return
}

// Atomically retain independent completion before ordinary completed-job pruning.
func finalizeAIRuleRetryTx(tx *bolt.Tx, j jobRecord) error {
	if j.Job.State != model.StatusSynced || j.ConfirmedSnapshot == "" || j.Superseded {
		return nil
	}
	var key string
	err := get(tx, "meta", "ai_rule_retry_job:"+string(j.Job.ID), &key)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var rec model.AIRuleRetryRecord
	if err = get(tx, "meta", key, &rec); err != nil {
		return err
	}
	c := rec.Candidate
	if !rec.Accepted || rec.FinalSnapshot != "" || j.Job.Bundle != c.To || j.Job.EntryID != c.EntryID || j.Job.Local != c.Local || j.Job.Generation != c.Generation {
		return nil
	}
	rec.FinalSnapshot = j.ConfirmedSnapshot
	rec.ConfirmedAt = time.Now().UTC()
	return put(tx, "meta", key, rec)
}
