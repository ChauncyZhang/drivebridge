package ai

import (
	"context"
	bolt "go.etcd.io/bbolt"
	"time"
)

func (r *Repository) ClaimNotification(ctx context.Context, cycle, reason string) (claimed bool, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		key := hashJSON([]string{cycle, reason})
		if tx.Bucket([]byte("notifications")).Get([]byte(key)) != nil {
			return nil
		}
		claimed = true
		return aiPut(tx, "notifications", key, time.Now().UTC())
	})
	return
}
