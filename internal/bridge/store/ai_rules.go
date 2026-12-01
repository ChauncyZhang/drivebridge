package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
	"os"
	"path/filepath"
)

func (s *Store) AIRules(ctx context.Context) (out []model.AIRuleRecord, err error) {
	out = []model.AIRuleRecord{}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		return each[model.AIRuleRecord](tx, "ai_rules", func(r model.AIRuleRecord) error { out = append(out, r); return nil })
	})
	return
}
func (s *Store) ActiveAIBundle(ctx context.Context, id model.EntryID) (out model.AIBundleRef, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error { return get(tx, "meta", "ai_active:"+string(id), &out) })
	return
}
func (s *Store) PublishAIRules(ctx context.Context, expected model.AIBundleRef, records []model.AIRuleRecord) error {
	if len(records) == 0 {
		return ErrIntegrity
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		key := "ai_active:" + string(records[0].Rule.EntryID)
		var current model.AIBundleRef
		er := get(tx, "meta", key, &current)
		if er != nil && !errors.Is(er, ErrNotFound) {
			return er
		}
		if current != expected {
			return model.ErrVersionChanged
		}
		for _, r := range records {
			if r.Rule.EntryID != records[0].Rule.EntryID || r.Rule.ID == "" || r.Quarantined {
				return ErrIntegrity
			}
			var old model.AIRuleRecord
			if er := get(tx, "ai_rules", r.Rule.ID, &old); er == nil {
				if old.Quarantined || old.Bundle != r.Bundle {
					return model.ErrVersionChanged
				}
				continue
			} else if !errors.Is(er, ErrNotFound) {
				return er
			}
			if r.Bundle.ID != "" {
				if er = s.pinAIBundleTx(tx, "rule:"+r.Rule.ID, r.Bundle); er != nil {
					return er
				}
			}
			if er = put(tx, "ai_rules", r.Rule.ID, r); er != nil {
				return er
			}
		}
		if records[0].Bundle.ID != "" {
			if er := s.pinAIBundleTx(tx, "active:"+string(records[0].Rule.EntryID)+":"+records[0].Bundle.ID, records[0].Bundle); er != nil {
				return er
			}
			return put(tx, "meta", key, records[0].Bundle)
		}
		return nil
	})
}
func (s *Store) BindAIJobBundle(ctx context.Context, id model.JobID, ref model.AIBundleRef) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		j, err := jobTx(tx, id)
		if err != nil {
			return err
		}
		if j.Job.State == model.StatusMerging || j.Job.State == model.StatusUploading || j.Job.State == model.StatusAwaitingVerification {
			return ErrBusy
		}
		if j.Job.Bundle == ref {
			return nil
		}
		if j.Job.Bundle.ID != "" || len(j.Operations) > 0 || j.Superseded {
			return model.ErrVersionChanged
		}
		if err = s.pinAIBundleTx(tx, "job:"+string(id), ref); err != nil {
			return err
		}
		j.Job.Bundle = ref
		return saveJob(tx, j)
	})
}
func (s *Store) AIQuarantined(ctx context.Context, ref model.AIBundleRef) (found bool, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		return each[model.AIRuleRecord](tx, "ai_rules", func(r model.AIRuleRecord) error {
			if r.Quarantined && r.Bundle == ref {
				found = true
			}
			return nil
		})
	})
	return
}
func (s *Store) QuarantineAIRule(ctx context.Context, id, reason string) error {
	records, err := s.AIRules(ctx)
	if err != nil {
		return err
	}
	denied := map[string]bool{id: true}
	found := false
	for _, r := range records {
		found = found || r.Rule.ID == id
	}
	if !found {
		return ErrNotFound
	}
	for changed := true; changed; {
		changed = false
		for _, r := range records {
			if denied[r.Rule.ID] {
				continue
			}
			for _, parent := range r.Parents {
				if denied[parent] {
					denied[r.Rule.ID] = true
					changed = true
					break
				}
			}
		}
	}
	expected := map[model.EntryID]model.AIBundleRef{}
	replacement := map[model.EntryID]model.AIBundleRef{}
	for _, r := range records {
		if !denied[r.Rule.ID] || r.Rule.Kind != "format" {
			continue
		}
		scope := r.Rule.EntryID
		if _, ok := expected[scope]; ok {
			continue
		}
		old, er := s.ActiveAIBundle(ctx, scope)
		if errors.Is(er, ErrNotFound) {
			continue
		}
		if er != nil {
			return er
		}
		expected[scope] = old
		raw, er := os.ReadFile(s.blobPath(model.BlobID(old.ID)))
		if er != nil {
			return er
		}
		var bundle markdown.RuleBundle
		if json.Unmarshal(raw, &bundle) != nil {
			return ErrIntegrity
		}
		bundle.ID = old.ID
		codec, er := markdown.NewCodec(bundle)
		if er != nil {
			return er
		}
		bundle = codec.Bundle()
		bundle.ID = ""
		survivors := []model.AILearnedRule{}
		for _, rule := range bundle.Learned {
			if !denied[rule.ID] {
				survivors = append(survivors, rule)
			}
		}
		bundle.Learned = survivors
		codec, er = markdown.NewCodec(bundle)
		if er != nil {
			return er
		}
		if _, er = s.PutBlob(ctx, bytes.NewReader(codec.Artifact())); er != nil {
			return er
		}
		replacement[scope] = codec.Ref()
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		for scope, old := range expected {
			var current model.AIBundleRef
			if er := get(tx, "meta", "ai_active:"+string(scope), &current); er != nil {
				return er
			}
			if current != old {
				return model.ErrVersionChanged
			}
		}
		for _, r := range records {
			if !denied[r.Rule.ID] {
				continue
			}
			r.Quarantined = true
			r.Reason = reason
			if er := put(tx, "ai_rules", r.Rule.ID, r); er != nil {
				return er
			}
		}
		for scope, ref := range replacement {
			if er := s.pinAIBundleTx(tx, "active:"+string(scope)+":"+ref.ID, ref); er != nil {
				return er
			}
			if er := put(tx, "meta", "ai_active:"+string(scope), ref); er != nil {
				return er
			}
		}
		return nil
	})
}

func (s *Store) stagingBundleTx(tx *bolt.Tx, entry model.Entry) (model.AIBundleRef, error) {
	fallback := s.currentAIBundle()
	if fallback.ID == "" || s.useLearnedAIBundle != nil && !s.useLearnedAIBundle() || entry.Kind != model.KindDocx {
		return fallback, nil
	}
	for _, id := range []model.EntryID{entry.ID, ""} {
		var active model.AIBundleRef
		if err := get(tx, "meta", "ai_active:"+string(id), &active); errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return fallback, err
		}
		var baseline, candidate struct {
			Rules json.RawMessage `json:"rules"`
		}
		a, er := os.ReadFile(filepath.Join(s.dir, "blobs", fallback.ID))
		if er != nil {
			return fallback, er
		}
		b, er := os.ReadFile(filepath.Join(s.dir, "blobs", active.ID))
		if er != nil {
			return fallback, er
		}
		if json.Unmarshal(a, &baseline) == nil && json.Unmarshal(b, &candidate) == nil && bytes.Equal(baseline.Rules, candidate.Rules) {
			return active, nil
		}
	}
	return fallback, nil
}
