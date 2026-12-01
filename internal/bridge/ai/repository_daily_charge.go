package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// RepositoryDailyChargeRequest binds a UTC-day counter to a previously
// observed original repository transaction.
type RepositoryDailyChargeRequest struct {
	Bootstrap               RepositoryBootstrapRequest `json:"bootstrap"`
	Snapshot                RepositoryBootstrap        `json:"snapshot"`
	DayUTC                  string                     `json:"day_utc"`
	Cycles                  []string                   `json:"cycles,omitempty"`
	Entries                 []string                   `json:"entries,omitempty"`
	At                      time.Time                  `json:"at,omitempty"`
	ExpectedAttempts        map[string]string          `json:"expected_attempts,omitempty"`
	SealAttempt             string                     `json:"seal_attempt,omitempty"`
	IncludeOriginalAttempts bool                       `json:"include_original_attempts,omitempty"`
}

// RepositoryDailyCharge contains only original reservation accounting.
// A missing row in a verified transaction is represented by an empty hash.
type RepositoryDailyCharge struct {
	DayUTC               string                           `json:"day_utc"`
	Cycles               map[string]RepositoryCycleCharge `json:"cycles,omitempty"`
	Entries              map[string]RepositoryEntryCycles `json:"entries,omitempty"`
	SnapshotSHA256       string                           `json:"snapshot_sha256"`
	OriginalFileIdentity string                           `json:"original_file_identity"`
	OriginalRevision     uint64                           `json:"original_revision"`
	CounterSHA256        string                           `json:"counter_sha256,omitempty"`
	Calls                int                              `json:"calls"`
	SealedAttemptSHA256  string                           `json:"sealed_attempt_sha256,omitempty"`
	OriginalAttempts     map[string]string                `json:"original_attempts,omitempty"`
}

func validDailyChargeRequest(req RepositoryDailyChargeRequest) bool {
	if !validCycleChargeQuery(req) {
		return false
	}
	if len(req.ExpectedAttempts) > 10000 || req.SealAttempt != "" && !repositoryUUID(req.SealAttempt) {
		return false
	}
	for id, witness := range req.ExpectedAttempts {
		if !repositoryUUID(id) || !repositoryHash(witness) || id == req.SealAttempt {
			return false
		}
	}
	day, err := time.Parse(time.DateOnly, req.DayUTC)
	return err == nil && day.Format(time.DateOnly) == req.DayUTC &&
		ValidRepositoryBootstrap(req.Bootstrap, req.Snapshot) && repositoryHash(req.Snapshot.FileIdentity)
}

func ValidRepositoryDailyCharge(req RepositoryDailyChargeRequest, charge RepositoryDailyCharge) bool {
	if !req.IncludeOriginalAttempts && len(charge.OriginalAttempts) > 0 || len(charge.OriginalAttempts) > charge.Calls {
		return false
	}
	if req.IncludeOriginalAttempts {
		for id, digest := range req.ExpectedAttempts {
			if charge.OriginalAttempts[id] != digest {
				return false
			}
		}
		for id, digest := range charge.OriginalAttempts {
			if !repositoryUUID(id) || !repositoryHash(digest) {
				return false
			}
		}
	}
	return validDailyChargeRequest(req) && validCycleCharges(req, charge.Cycles) && validEntryCycleCharges(req, charge.Entries) && charge.DayUTC == req.DayUTC &&
		charge.SnapshotSHA256 == hashJSON(req.Snapshot) &&
		charge.OriginalFileIdentity == req.Snapshot.FileIdentity &&
		charge.OriginalRevision == req.Snapshot.Revision && charge.Calls >= len(req.ExpectedAttempts) &&
		(req.SealAttempt != "" && repositoryHash(charge.SealedAttemptSHA256) || req.SealAttempt == "" && charge.SealedAttemptSHA256 == "") &&
		(repositoryHash(charge.CounterSHA256) || charge.CounterSHA256 == "" && charge.Calls == 0)
}

func ReadRepositoryDailyCharge(ctx context.Context, req RepositoryDailyChargeRequest) (charge RepositoryDailyCharge, err error) {
	if !validDailyChargeRequest(req) {
		return charge, model.ErrIdentityChanged
	}
	err = readOriginalRepository(ctx, req.Bootstrap, func(repo *Repository) error {
		var err error
		charge, err = repo.RepositoryDailyCharge(ctx, req)
		return err
	})
	if err != nil {
		return RepositoryDailyCharge{}, err
	}
	return charge, nil
}

func (r *Repository) RepositoryDailyCharge(ctx context.Context, req RepositoryDailyChargeRequest) (RepositoryDailyCharge, error) {
	if !validDailyChargeRequest(req) {
		return RepositoryDailyCharge{}, model.ErrIdentityChanged
	}
	before, err := r.RepositoryBootstrap(ctx, req.Bootstrap)
	if err != nil {
		return RepositoryDailyCharge{}, err
	}
	digest := hashJSON(before)
	if digest != hashJSON(req.Snapshot) {
		return RepositoryDailyCharge{}, model.ErrVersionChanged
	}
	charge := RepositoryDailyCharge{DayUTC: req.DayUTC, SnapshotSHA256: digest,
		OriginalFileIdentity: before.FileIdentity, OriginalRevision: before.Revision}
	err = r.db.View(func(tx *bolt.Tx) error {
		if uint64(tx.ID()) != before.Revision {
			return model.ErrVersionChanged
		}
		var err error
		charge.Cycles, err = readRepositoryCycleCharges(ctx, tx, req)
		if err != nil {
			return err
		}
		charge.Entries, err = readRepositoryEntryCycles(ctx, tx, req)
		if err != nil {
			return err
		}
		budget := tx.Bucket([]byte("budgets"))
		if budget == nil {
			if before.HasBudgets || before.Floor != "1" {
				return ErrEvidenceIntegrity
			}
			return ctx.Err()
		}
		key := []byte("day:" + req.DayUTC)
		if budget.Bucket(key) != nil {
			return ErrEvidenceIntegrity
		}
		if row := budget.Get(key); row != nil {
			calls, err := decodeDailyCalls(row)
			if err != nil {
				return err
			}
			charge.Calls, charge.CounterSHA256 = calls, hashBytes(row)
		}
		if charge.Calls < len(req.ExpectedAttempts) {
			return ErrEvidenceIntegrity
		}
		for id, expected := range req.ExpectedAttempts {
			witness, err := originalDailyAttempt(tx, req.DayUTC, id)
			if err != nil || witness != expected {
				return ErrEvidenceIntegrity
			}
		}
		if req.IncludeOriginalAttempts && charge.Calls > 0 {
			attempts := map[string]string{}
			if err := tx.Bucket([]byte("attempts")).ForEach(func(key, raw []byte) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				var a attempt
				if json.Unmarshal(raw, &a) != nil || a.Started.IsZero() {
					return ErrEvidenceIntegrity
				}
				if a.Started.UTC().Format(time.DateOnly) != req.DayUTC {
					return nil
				}
				if !repositoryUUID(string(key)) || len(attempts) >= charge.Calls {
					return ErrEvidenceIntegrity
				}
				witness, err := originalDailyAttemptWitness(a, req.DayUTC, string(key))
				if err != nil {
					return err
				}
				attempts[string(key)] = witness
				return nil
			}); err != nil {
				return err
			}
			charge.OriginalAttempts = attempts
		}
		if req.SealAttempt != "" {
			if charge.Calls <= len(req.ExpectedAttempts) {
				return ErrEvidenceIntegrity
			}
			witness, err := originalDailyAttempt(tx, req.DayUTC, req.SealAttempt)
			if err != nil {
				return err
			}
			charge.SealedAttemptSHA256 = witness
		}
		return ctx.Err()
	})
	if err != nil {
		return RepositoryDailyCharge{}, err
	}
	after, err := r.RepositoryBootstrap(ctx, req.Bootstrap)
	if err != nil {
		return RepositoryDailyCharge{}, err
	}
	if hashJSON(after) != digest {
		return RepositoryDailyCharge{}, model.ErrVersionChanged
	}
	return charge, nil
}

func decodeDailyCalls(raw []byte) (int, error) {
	if len(raw) > 16<<10 {
		return 0, ErrEvidenceIntegrity
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return 0, ErrEvidenceIntegrity
	}
	seen := map[string]bool{}
	var calls *int
	for d.More() {
		token, err := d.Token()
		field, ok := token.(string)
		if err != nil || !ok || seen[field] {
			return 0, ErrEvidenceIntegrity
		}
		seen[field] = true
		if field == "Calls" {
			err = d.Decode(&calls)
		} else {
			var ignored json.RawMessage
			err = d.Decode(&ignored)
		}
		if err != nil {
			return 0, ErrEvidenceIntegrity
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || calls == nil || *calls < 0 {
		return 0, ErrEvidenceIntegrity
	}
	if _, err := d.Token(); err != io.EOF {
		return 0, ErrEvidenceIntegrity
	}
	return *calls, nil
}

func originalDailyAttempt(tx *bolt.Tx, day, id string) (string, error) {
	var a attempt
	if err := aiGet(tx, "attempts", id, &a); err != nil {
		return "", ErrEvidenceIntegrity
	}
	return originalDailyAttemptWitness(a, day, id)
}

func originalDailyAttemptWitness(a attempt, day, id string) (string, error) {
	if a.ID != id || a.Cycle == "" || !validKind(a.Kind) || a.Started.IsZero() ||
		a.Started.UTC().Format(time.DateOnly) != day || a.Budget <= 0 || a.Budget > 90*time.Second {
		return "", ErrEvidenceIntegrity
	}
	// A later accepted completion may update usage, never the reservation.
	fields := []any{a.ID, a.Cycle, a.Kind, a.Started.UTC(), a.Budget}
	if owner := a.EvaluationOwner; owner != nil {
		if !repositoryUUID(owner.ID) || owner.Revision == 0 {
			return "", ErrEvidenceIntegrity
		}
		fields = append(fields, owner)
	}
	return hashJSON(fields), nil
}
