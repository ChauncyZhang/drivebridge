package ai

import (
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func (r *Repository) PublishRules(ctx context.Context, records []model.AIRuleRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.db.Update(func(tx *bolt.Tx) error {
		for _, record := range records {
			if record.Rule.ID == "" || record.Evidence.Kind == "" {
				return ErrNotFound
			}
			var old model.AIRuleRecord
			if er := aiGet(tx, "registry", record.Rule.ID, &old); er == nil {
				if old.Quarantined {
					continue
				}
				if hashJSON(old.Rule) != hashJSON(record.Rule) {
					return ErrTaskChanged
				}
			} else if !errors.Is(er, ErrNotFound) {
				return er
			}
			if er := aiPut(tx, "registry", record.Rule.ID, record); er != nil {
				return er
			}
		}
		return nil
	})
}
func (r *Repository) Rules(ctx context.Context) (out []model.AIRuleRecord, err error) {
	out = []model.AIRuleRecord{}
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("registry")).ForEach(func(k, _ []byte) error {
			var record model.AIRuleRecord
			if er := aiGet(tx, "registry", string(k), &record); er != nil {
				return er
			}
			out = append(out, record)
			return nil
		})
	})
	return
}
func (r *Repository) Quarantine(ctx context.Context, id, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.db.Update(func(tx *bolt.Tx) error {
		var record model.AIRuleRecord
		if err := aiGet(tx, "registry", id, &record); err != nil {
			return err
		}
		record.Quarantined = true
		record.Reason = reason
		return aiPut(tx, "registry", id, record)
	})
}
