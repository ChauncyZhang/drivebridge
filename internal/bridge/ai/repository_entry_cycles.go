package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"time"

	bolt "go.etcd.io/bbolt"
)

const EntryCycleWindow = 24 * time.Hour

type RepositoryEntryCycles struct {
	CounterSHA256 string               `json:"counter_sha256,omitempty"`
	Reservations  map[string]time.Time `json:"reservations,omitempty"`
}

func decodeEntryCycles(raw []byte) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, ErrEvidenceIntegrity
	}
	for d.More() {
		key, err := d.Token()
		id, ok := key.(string)
		if err != nil || !ok || id == "" || !out[id].IsZero() {
			return nil, ErrEvidenceIntegrity
		}
		var at time.Time
		if d.Decode(&at) != nil || at.IsZero() {
			return nil, ErrEvidenceIntegrity
		}
		out[id] = at
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return nil, ErrEvidenceIntegrity
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, ErrEvidenceIntegrity
	}
	return out, nil
}

func validEntryCycleCharges(req RepositoryDailyChargeRequest, entries map[string]RepositoryEntryCycles) bool {
	if len(entries) != len(req.Entries) {
		return false
	}
	for _, key := range req.Entries {
		row, ok := entries[key]
		if !ok || !repositoryHash(row.CounterSHA256) && (row.CounterSHA256 != "" || len(row.Reservations) != 0) {
			return false
		}
		for cycle, at := range row.Reservations {
			if cycle == "" || at.IsZero() {
				return false
			}
		}
	}
	return true
}

func readRepositoryEntryCycles(ctx context.Context, tx *bolt.Tx, req RepositoryDailyChargeRequest) (map[string]RepositoryEntryCycles, error) {
	if len(req.Entries) == 0 {
		return nil, nil
	}
	entries := make(map[string]RepositoryEntryCycles, len(req.Entries))
	for _, key := range req.Entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row, err := originalEntryCycleCounterTx(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		entries[key] = row
	}
	return entries, nil
}

// reserveCoordinatedEntryCycle keeps the original local keys coherent and
// shares only the rolling limit with peers, never copies their other cycles.
func (r *Repository) reserveCoordinatedEntryCycle(ctx context.Context, keys []string, cycle string, now time.Time) error {
	req := CoordinatedBudgetRequest{At: now, Adopt: true, Entries: keys}
	return r.withBudgetAdmission(ctx, req, func(ctx context.Context, external CoordinatedBudgetUsage, seal func(context.Context, string) error) error {
		changed := false
		err := r.update(ctx, func(tx *bolt.Tx) error {
			known := make(map[string]map[string]time.Time, len(keys))
			local, all := map[string]time.Time{}, map[string]time.Time{}
			for _, key := range keys {
				row, err := originalEntryCycleCounterTx(ctx, tx, key)
				if err != nil {
					return err
				}
				known[key] = row.Reservations
				copyWindowReservations(local, row.Reservations, now)
			}
			maps.Copy(all, local)
			copyWindowReservations(all, external.EntryCycles, now)
			at, exists := all[cycle]
			if !exists {
				if len(all) >= 3 {
					return budgetLimit("entry_cycles_24h", int64(len(all)), 3)
				}
				at = now
			}
			if _, recorded := local[cycle]; !recorded {
				local[cycle] = at
			}
			for _, key := range keys {
				if maps.EqualFunc(local, known[key], time.Time.Equal) {
					continue
				}
				if err := aiPut(tx, "budgets", "entry-cycles:"+key, local); err != nil {
					return err
				}
				changed = true
			}
			return nil
		})
		if err != nil || !changed {
			return err
		}
		return seal(ctx, "")
	})
}

func copyWindowReservations(to, from map[string]time.Time, now time.Time) {
	for id, at := range from {
		if now.Sub(at) < EntryCycleWindow && at.After(to[id]) {
			to[id] = at
		}
	}
}
