package ai

import (
	"context"
	"encoding/json"
	"time"

	bolt "go.etcd.io/bbolt"
)

type FailureHealth struct {
	SchemaVersion int             `json:"schema_version"`
	State         string          `json:"state"`
	Domains       map[string]int  `json:"domains"`
	Active        int             `json:"active"`
	WaitingSlot   int             `json:"waiting_slot"`
	Pending       int             `json:"pending"`
	Scans         []FailureCursor `json:"scans"`
}

// Only a fully accepted page may mark a scope ready. Transport/protocol errors
// preserve the intake cursor and never masquerade as an empty healthy account.
func (r *Repository) NoteFailureScan(ctx context.Context, scope FailureScope, state, code string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.checkFailureScope(scope); err != nil {
		return err
	}
	if scope.ConfigID == "" || scope.ProfileID == "" || scope.IdentityHash == "" || scope.MountID == "" && scope.RepositoryID == "" {
		return ErrFailurePage
	}
	switch state {
	case "waiting_worker", "waiting_upgrade", "waiting_identity", "disabled", "waiting_service":
	default:
		return ErrFailurePage
	}
	return r.update(ctx, func(tx *bolt.Tx) error {
		var cursor FailureCursor
		if raw := tx.Bucket([]byte("failure_cursors")).Get([]byte(scope.key())); raw != nil {
			if err := json.Unmarshal(raw, &cursor); err != nil {
				return err
			}
			if cursor.SchemaVersion != 1 {
				return ErrFailurePage
			}
		}
		if cursor.Complete {
			cursor.Through = 0
		}
		cursor.SchemaVersion, cursor.Scope, cursor.State, cursor.LastError, cursor.Complete, cursor.UpdatedAt = 1, scope, state, code, false, time.Now().UTC()
		return aiPut(tx, "failure_cursors", scope.key(), cursor)
	})
}

func (r *Repository) FailureHealth(ctx context.Context) (FailureHealth, error) {
	health := newFailureHealth()
	err := r.view(ctx, func(tx *bolt.Tx) error {
		return r.readFailureHealth(ctx, tx, &health, nil)
	})
	return health, err
}

func newFailureHealth() FailureHealth {
	return FailureHealth{SchemaVersion: 1, State: "unknown", Domains: map[string]int{"file": 0, "directory": 0, "namespace": 0, "history": 0}, Scans: []FailureCursor{}}
}

func (r *Repository) readFailureHealth(ctx context.Context, tx *bolt.Tx, health *FailureHealth, visit func(Task)) error {
	complete := true
	if err := tx.Bucket([]byte("failure_cursors")).ForEach(func(_, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var cursor FailureCursor
		if err := json.Unmarshal(raw, &cursor); err != nil {
			return err
		}
		if cursor.SchemaVersion != 1 {
			return ErrFailurePage
		}
		health.Scans = append(health.Scans, cursor)
		complete = complete && cursor.Complete && cursor.State == "ready"
		return nil
	}); err != nil {
		return err
	}
	current := 0
	if err := tx.Bucket([]byte("failure_intake")).ForEach(func(_, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row FailureIntake
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if row.SchemaVersion != 1 {
			return ErrFailurePage
		}
		if row.Current {
			health.Domains[row.Failure.Domain]++
			current++
		}
		return nil
	}); err != nil {
		return err
	}
	if err := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var t Task
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		if !terminal(t.State) {
			health.Pending++
		}
		active, err := r.activeTaskAdmissionTx(tx, t)
		if err != nil {
			return err
		}
		if active {
			health.Active++
		}
		if t.State == "waiting_slot" {
			health.WaitingSlot++
		}
		if visit != nil {
			visit(t)
		}
		return nil
	}); err != nil {
		return err
	}
	if len(health.Scans) > 0 {
		switch {
		case !complete:
			health.State = "incomplete"
		case current > 0:
			health.State = "issues"
		case health.Pending > 0:
			health.State = "verifying"
		default:
			health.State = "healthy"
		}
	}
	return ctx.Err()
}
