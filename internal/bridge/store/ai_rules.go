package store

import (
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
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
				if old.Quarantined {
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
	return s.update(ctx, func(tx *bolt.Tx) error {
		var root model.AIRuleRecord
		if err := get(tx, "ai_rules", id, &root); err != nil {
			return err
		}
		var records []model.AIRuleRecord
		if err := each[model.AIRuleRecord](tx, "ai_rules", func(r model.AIRuleRecord) error { records = append(records, r); return nil }); err != nil {
			return err
		}
		denied := map[string]bool{id: true}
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
		for _, r := range records {
			if !denied[r.Rule.ID] {
				continue
			}
			r.Quarantined = true
			r.Reason = reason
			if err := put(tx, "ai_rules", r.Rule.ID, r); err != nil {
				return err
			}
			if err := tx.Bucket([]byte("meta")).Delete([]byte("ai_active:" + string(r.Rule.EntryID))); err != nil {
				return err
			}
		}
		return nil
	})
}
