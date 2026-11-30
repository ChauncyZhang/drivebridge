package ai

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const historicalTaskScanKey = "historical_task_scan_v1"
const historicalTaskInventoryBucket = "historical_task_inventory"
const historicalTaskScanPageBytes = 1 << 20

// Complete means a bounded traversal reached its original high-water, not that
// these observations form a fresh protection snapshot. A later round finds new
// keys behind the cursor and changed original rows. Final publication still
// needs the original account-exclusive, complete source/reference handshake.
type HistoricalTaskScan struct {
	SchemaVersion int    `json:"schema_version"`
	Source        string `json:"source"`
	ScopeHash     string `json:"scope_hash"`
	Round         uint64 `json:"round"`
	After         []byte `json:"after,omitempty"`
	Through       []byte `json:"through,omitempty"`
	Complete      bool   `json:"complete"`
}

// This descriptor deliberately carries no Task/private binding or executable
// request. The original task/archive and quota remain authoritative. Unknown or
// malformed rows receive an observable disposition without starving later rows.
type HistoricalTaskObservation struct {
	SchemaVersion         int            `json:"schema_version"`
	Source                string         `json:"source"`
	ScopeHash             string         `json:"scope_hash"`
	ObservedRound         uint64         `json:"observed_round"`
	Key                   []byte         `json:"key"`
	RawHash               string         `json:"raw_hash"`
	TaskID                string         `json:"task_id,omitempty"`
	TaskRevision          uint64         `json:"task_revision,omitempty"`
	Target                model.AITarget `json:"target"`
	CycleID               string         `json:"cycle_id,omitempty"`
	State                 string         `json:"state,omitempty"`
	CancellationRequested bool           `json:"cancellation_requested,omitempty"`
	HasApply              bool           `json:"has_apply,omitempty"`
	HasRecovery           bool           `json:"has_recovery,omitempty"`
	TargetBinding         string         `json:"target_binding,omitempty"`
	Disposition           string         `json:"disposition"`
}

type HistoricalTaskScanPage struct {
	Scan         HistoricalTaskScan          `json:"scan"`
	Observations []HistoricalTaskObservation `json:"observations"`
}

type HistoricalTaskInventoryPage struct {
	HistoricalTaskScanPage
	Next     []byte `json:"next,omitempty"`
	Complete bool   `json:"complete"`
}

func (r *Repository) historicalTaskScanTx(tx *bolt.Tx) (s HistoricalTaskScan, err error) {
	s = HistoricalTaskScan{SchemaVersion: 1, Source: r.protection.source, ScopeHash: hashJSON(r.protection.scope)}
	raw := tx.Bucket([]byte("meta")).Get([]byte(historicalTaskScanKey))
	b := tx.Bucket([]byte(historicalTaskInventoryBucket))
	if raw == nil {
		if b != nil {
			if key, _ := b.Cursor().First(); key != nil {
				return s, ErrEvidenceIntegrity
			}
		}
		return s, nil
	}
	if json.Unmarshal(raw, &s) != nil || s.SchemaVersion != 1 || s.Source != r.protection.source || s.ScopeHash != hashJSON(r.protection.scope) || s.Round == 0 || b == nil || bytes.Compare(s.After, s.Through) > 0 || s.Complete && !bytes.Equal(s.After, s.Through) || !s.Complete && bytes.Compare(s.After, s.Through) >= 0 {
		return HistoricalTaskScan{}, ErrEvidenceIntegrity
	}
	return s, nil
}

type historicalRequestPresence bool

func (p *historicalRequestPresence) UnmarshalJSON(raw []byte) error {
	*p = historicalRequestPresence(!bytes.Equal(bytes.TrimSpace(raw), []byte("null")))
	return nil
}

func observeHistoricalTask(s HistoricalTaskScan, key, raw []byte) HistoricalTaskObservation {
	o := HistoricalTaskObservation{SchemaVersion: 1, Source: s.Source, ScopeHash: s.ScopeHash, ObservedRound: s.Round, Key: append([]byte(nil), key...), RawHash: hashBytes(raw), Disposition: "invalid_task"}
	// Inspect metadata only. Do not decode/copy captured bodies, candidates or
	// unknown request payloads into this observation or treat them as executable.
	var task struct {
		ID                    string                    `json:"id"`
		Revision              uint64                    `json:"revision"`
		Target                model.AITarget            `json:"target"`
		CycleID               string                    `json:"cycle_id"`
		State                 string                    `json:"state"`
		CancellationRequested bool                      `json:"cancellation_requested"`
		TargetBinding         string                    `json:"target_binding"`
		Apply                 historicalRequestPresence `json:"apply"`
		Recovery              historicalRequestPresence `json:"recovery"`
	}
	if json.Unmarshal(raw, &task) != nil || task.ID != string(key) || task.Revision == 0 {
		return o
	}
	o.TaskID, o.TaskRevision, o.Target, o.CycleID = task.ID, task.Revision, task.Target, task.CycleID
	o.State, o.CancellationRequested, o.HasApply, o.HasRecovery, o.TargetBinding = task.State, task.CancellationRequested, bool(task.Apply), bool(task.Recovery), task.TargetBinding
	o.Disposition = "waiting_verification"
	if task.Target.MountID == "" && task.Target.ProfileID == "" {
		o.Disposition = "waiting_identity"
	} else if task.Target.Type == "" || task.Target.ProfileID == "" {
		o.Disposition = "waiting_binding"
	}
	return o
}

func validHistoricalTaskObservation(s HistoricalTaskScan, key []byte, row HistoricalTaskObservation) bool {
	if row.SchemaVersion != 1 || row.Source != s.Source || row.ScopeHash != s.ScopeHash || !bytes.Equal(row.Key, key) || row.ObservedRound == 0 || row.ObservedRound > s.Round || !repositoryHash(row.RawHash) {
		return false
	}
	switch row.Disposition {
	case "invalid_task":
		return row.TaskID == "" && row.TaskRevision == 0
	case "waiting_identity", "waiting_binding", "waiting_verification":
		return row.TaskID == string(key) && row.TaskRevision > 0
	}
	return false
}

// Pending historical adoption owns the original record, even when it has not
// spent quota yet. Read the same validated edges in both early and final prune
// transactions. A later retirement protocol may release these observations;
// enumeration or a disappearing source is never such a release.
func (r *Repository) historicalTaskReferencesTx(ctx context.Context, tx *bolt.Tx, refs retentionReferences) error {
	b := tx.Bucket([]byte(historicalTaskInventoryBucket))
	if b == nil && tx.Bucket([]byte("meta")).Get([]byte(historicalTaskScanKey)) == nil {
		return nil
	}
	if r.protection == nil {
		return ErrEvidenceIntegrity
	}
	s, err := r.historicalTaskScanTx(tx)
	if err != nil {
		return err
	}
	if b == nil {
		return nil
	}
	return b.ForEach(func(key, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row HistoricalTaskObservation
		if json.Unmarshal(raw, &row) != nil || !validHistoricalTaskObservation(s, key, row) {
			return ErrEvidenceIntegrity
		}
		refs.tasks[string(key)] = true
		return nil
	})
}

// ScanHistoricalTasks atomically publishes at most limit observations and its
// continuation. It includes terminal/unknown rows, never changes original task
// or budget data, and never authorizes dispatch. A lost reply is recovered from
// the durable inventory; the next call continues rather than re-scanning row1.
func (r *Repository) ScanHistoricalTasks(ctx context.Context, limit int) (out HistoricalTaskScanPage, err error) {
	return r.scanHistoricalTasks(ctx, limit, false)
}

// ScanRetainedTaskReceipts also exposes in-flight native requests to the
// manager holding the offline original writer, without pinning them in history.
func (r *Repository) ScanRetainedTaskReceipts(ctx context.Context, limit int) (HistoricalTaskScanPage, error) {
	if r.protection == nil || r.protection.chargeFence == nil || r.budgetAdmission != nil {
		return HistoricalTaskScanPage{}, ErrRepositoryProtectionRequired
	}
	return r.scanHistoricalTasks(ctx, limit, true)
}

func (r *Repository) scanHistoricalTasks(ctx context.Context, limit int, retained bool) (out HistoricalTaskScanPage, err error) {
	if r.protection == nil {
		return out, ErrRepositoryProtectionRequired
	}
	if limit < 1 || limit > 500 {
		return out, ErrFailurePage
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		return r.scanHistoricalTasksTx(ctx, tx, limit, retained, &out)
	})
	if err != nil {
		return HistoricalTaskScanPage{}, err
	}
	return out, nil
}

func (r *Repository) scanHistoricalTasksTx(ctx context.Context, tx *bolt.Tx, limit int, retained bool, out *HistoricalTaskScanPage) error {
	s, err := r.historicalTaskScanTx(tx)
	if err != nil {
		return err
	}
	tasks := tx.Bucket([]byte("tasks")).Cursor()
	if s.Round == 0 || s.Complete {
		if s.Round == ^uint64(0) {
			return ErrEvidenceIntegrity
		}
		s.Round++
		s.After, s.Complete = nil, false
		last, _ := tasks.Last()
		s.Through = append([]byte(nil), last...)
	}
	inventory, err := tx.CreateBucketIfNotExists([]byte(historicalTaskInventoryBucket))
	if err != nil {
		return err
	}
	var key, raw []byte
	if len(s.After) == 0 {
		key, raw = tasks.First()
	} else {
		key, raw = tasks.Seek(s.After)
		if bytes.Equal(key, s.After) {
			key, raw = tasks.Next()
		}
	}
	// Always allow one original row, even when it exceeds the byte allowance;
	// retaining that row and advancing is preferable to skipping or starving it.
	inspected, inspectedBytes := 0, 0
	for key != nil && bytes.Compare(key, s.Through) <= 0 && inspected < limit && inspectedBytes < historicalTaskScanPageBytes {
		if inspected > 0 && len(raw) > historicalTaskScanPageBytes-inspectedBytes {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		origin, err := r.nativeTaskOriginTx(tx, string(key))
		if err != nil {
			return err
		}
		if origin == nativeTaskCreated {
			if err := inventory.Delete(key); err != nil {
				return err
			}
			if retained {
				row := observeHistoricalTask(s, key, raw)
				if row.awaitsOriginalReceipt() {
					out.Observations = append(out.Observations, row)
				}
			}
		} else {
			row := observeHistoricalTask(s, key, raw)
			encoded, err := json.Marshal(row)
			if err != nil {
				return err
			}
			if err = inventory.Put(key, encoded); err != nil {
				return err
			}
			out.Observations = append(out.Observations, row)
		}
		inspected++
		inspectedBytes += len(raw)
		s.After = append([]byte(nil), key...)
		key, raw = tasks.Next()
	}
	if key == nil || bytes.Compare(key, s.Through) > 0 {
		s.Complete, s.After = true, append([]byte(nil), s.Through...)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	out.Scan = s
	return aiPut(tx, "meta", historicalTaskScanKey, s)
}

func (row HistoricalTaskObservation) awaitsOriginalReceipt() bool {
	switch row.State {
	case "executing", "verifying":
		return row.HasApply
	case "executing_recovery", "verifying_recovery":
		return row.HasRecovery
	case "waiting_worker", "waiting_condition":
		return row.HasApply || row.HasRecovery
	}
	return false
}

// Complete here describes only this inventory-page traversal. Scan.Complete is
// separate, and neither grants a fresh source snapshot, quota or completion.
func (r *Repository) HistoricalTaskInventory(ctx context.Context, after []byte, limit int) (out HistoricalTaskInventoryPage, err error) {
	if r.protection == nil {
		return out, ErrRepositoryProtectionRequired
	}
	if limit < 1 || limit > 500 {
		return out, ErrFailurePage
	}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		out.Scan, err = r.historicalTaskScanTx(tx)
		if err != nil {
			return err
		}
		b := tx.Bucket([]byte(historicalTaskInventoryBucket))
		if b == nil {
			out.Complete = true
			return nil
		}
		c := b.Cursor()
		key, raw := c.Seek(after)
		if len(after) != 0 && bytes.Equal(key, after) {
			key, raw = c.Next()
		}
		for key != nil && len(out.Observations) < limit {
			if err := ctx.Err(); err != nil {
				return err
			}
			var row HistoricalTaskObservation
			if json.Unmarshal(raw, &row) != nil || !validHistoricalTaskObservation(out.Scan, key, row) {
				return ErrEvidenceIntegrity
			}
			out.Observations = append(out.Observations, row)
			out.Next = append([]byte(nil), key...)
			key, raw = c.Next()
		}
		out.Complete = key == nil
		return ctx.Err()
	})
	if err != nil {
		return HistoricalTaskInventoryPage{}, err
	}
	return out, nil
}

// MigratedLegacyState reports whether this repository protects pre-upgrade
// data. Fresh protected roots have no legacy task references to reconcile.
func (r *Repository) MigratedLegacyState() bool {
	return r.protection != nil && !r.protection.upgrade.OriginalAbsent
}
