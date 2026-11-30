package ai

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type evaluationAttemptExchange struct {
	StartedAt      time.Time `json:"started_at"`
	RequestSHA256  string    `json:"request_sha256"`
	PromptSHA256   string    `json:"prompt_sha256"`
	SchemaSHA256   string    `json:"schema_sha256"`
	ProviderSHA256 string    `json:"provider_sha256"`
	HTTPStatus     int       `json:"http_status,omitempty"`
}

func bindEvaluationAttemptTx(tx *bolt.Tx, id string, owner evaluationChargeTask) error {
	var a attempt
	if err := aiGet(tx, "attempts", id, &a); err != nil {
		return err
	}
	var task Task
	if err := aiGet(tx, "tasks", owner.ID, &task); err != nil {
		return err
	}
	if !repositoryUUID(id) || a.ID != id || a.Cycle != task.CycleID || a.EvaluationOwner != nil || a.Exchange != nil {
		return ErrEvidenceIntegrity
	}
	a.EvaluationOwner = &owner
	return aiPut(tx, "attempts", id, a)
}

type evaluationExchangeKey struct{}

type evaluationExchangeRecorder struct {
	repo      *Repository
	attemptID string
}

// Record the transport boundary before giving the request to the HTTP client.
// Until a response is observed the remote outcome remains unconfirmed.
func (e evaluationExchangeRecorder) begin(ctx context.Context, proof evaluationAttemptExchange) error {
	return e.repo.update(ctx, func(tx *bolt.Tx) error {
		var a attempt
		if err := aiGet(tx, "attempts", e.attemptID, &a); err != nil {
			return err
		}
		if a.ID != e.attemptID || a.EvaluationOwner == nil || a.Exchange != nil || a.Finished {
			return ErrEvidenceIntegrity
		}
		var task Task
		if err := aiGet(tx, "tasks", a.EvaluationOwner.ID, &task); err != nil {
			return err
		}
		if task.Revision != a.EvaluationOwner.Revision || task.CancellationRequested || task.CycleID != a.Cycle {
			return ErrTaskChanged
		}
		proof.StartedAt = time.Now().UTC()
		if proof.StartedAt.Before(a.Started) || !proof.StartedAt.Before(a.Started.Add(a.Budget)) {
			return ErrBudget
		}
		a.Exchange = &proof
		return aiPut(tx, "attempts", e.attemptID, a)
	})
}

func (e evaluationExchangeRecorder) observeResponse(ctx context.Context, status int) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	// Keep processing an already received response if evidence persistence is
	// unavailable. Readback will see an unconfirmed exchange in that case.
	_ = e.repo.update(ctx, func(tx *bolt.Tx) error {
		var a attempt
		if err := aiGet(tx, "attempts", e.attemptID, &a); err != nil {
			return err
		}
		if a.ID != e.attemptID || a.EvaluationOwner == nil || a.Exchange == nil || a.Exchange.HTTPStatus != 0 || status < 200 || status > 599 {
			return ErrEvidenceIntegrity
		}
		a.Exchange.HTTPStatus = status
		return aiPut(tx, "attempts", e.attemptID, a)
	})
}

// EvaluationModelEvidence separates budget reservations from observed HTTP
// responses. A missing response or older reservation is never a proven call.
type EvaluationModelEvidence struct {
	SchemaVersion int    `json:"schema_version"`
	TaskID        string `json:"task_id"`
	TaskRevision  uint64 `json:"task_revision"`
	CycleID       string `json:"cycle_id"`
	Reservations  int    `json:"reservations"`
	Responses     int    `json:"responses"`
	Unconfirmed   int    `json:"unconfirmed"`
	ReservedOnly  int    `json:"reserved_only"`
	Unattributed  int    `json:"unattributed"`
	UsageKnown    bool   `json:"usage_known"`
	InputTokens   uint64 `json:"input_tokens"`
	OutputTokens  uint64 `json:"output_tokens"`
	AttemptSHA256 string `json:"attempt_sha256"`
}

func (e EvaluationModelEvidence) Valid() bool {
	remaining := e.Reservations
	for _, count := range []int{e.Responses, e.Unconfirmed, e.ReservedOnly, e.Unattributed} {
		if count < 0 || count > remaining {
			return false
		}
		remaining -= count
	}
	return e.SchemaVersion == 1 && repositoryUUID(e.TaskID) && e.TaskRevision != 0 && repositoryHash(e.CycleID) &&
		remaining == 0 && repositoryHash(e.AttemptSHA256) &&
		(e.UsageKnown && e.Responses == e.Reservations || !e.UsageKnown && e.InputTokens == 0 && e.OutputTokens == 0)
}

// OriginalEvaluationModelEvidence reads only the original admitted evaluation
// episode and reconciles its attempts with that cycle's durable charge ledger.
func (r *Repository) OriginalEvaluationModelEvidence(ctx context.Context, scope FailureScope, expected model.AIFailure) (*EvaluationModelEvidence, error) {
	if r.protection == nil || r.protection.chargeFence == nil {
		return nil, ErrRepositoryProtectionRequired
	}
	task, err := r.OriginalEvaluationTask(ctx, scope, expected)
	if err != nil || task == nil || !evaluationTask(*task) {
		return nil, err
	}
	out := EvaluationModelEvidence{SchemaVersion: 1, TaskID: task.ID, TaskRevision: task.Revision, CycleID: task.CycleID, UsageKnown: true}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		var current Task
		if err := aiGet(tx, "tasks", task.ID, &current); err != nil {
			return err
		}
		if current.Revision != task.Revision {
			return ErrTaskChanged
		}
		var counters budgetCount
		if err := aiGet(tx, "budgets", "cycle:"+task.CycleID, &counters); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		var witnesses []string
		var learning int
		err := tx.Bucket([]byte("attempts")).ForEach(func(key, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var a attempt
			if err := json.Unmarshal(raw, &a); err != nil {
				return err
			}
			if a.Cycle != task.CycleID {
				return nil
			}
			witness, err := originalDailyAttemptWitness(a, a.Started.UTC().Format(time.DateOnly), string(key))
			if err != nil {
				return err
			}
			if err := out.observeAttempt(a); err != nil {
				return err
			}
			if a.Kind == "learn_rule" {
				learning++
			}
			witnesses = append(witnesses, hashJSON([]any{witness, a.Exchange, a.Finished, a.Usage}))
			return nil
		})
		if err != nil {
			return err
		}
		if counters.Calls != out.Reservations-learning || counters.Learning != learning {
			return ErrEvidenceIntegrity
		}
		if !out.UsageKnown {
			out.InputTokens, out.OutputTokens = 0, 0
		}
		out.AttemptSHA256 = hashJSON([]any{task.ID, task.CycleID, witnesses})
		if !out.Valid() {
			return ErrEvidenceIntegrity
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (e *EvaluationModelEvidence) observeAttempt(a attempt) error {
	e.Reservations++
	if a.EvaluationOwner == nil || a.EvaluationOwner.ID != e.TaskID {
		e.Unattributed++
		e.UsageKnown = false
		return nil
	}
	if a.EvaluationOwner.Revision > e.TaskRevision {
		return ErrEvidenceIntegrity
	}
	exchange := a.Exchange
	if exchange == nil {
		e.ReservedOnly++
		e.UsageKnown = false
		return nil
	}
	if exchange.StartedAt.Before(a.Started) || !exchange.StartedAt.Before(a.Started.Add(a.Budget)) ||
		!repositoryHash(exchange.RequestSHA256) || !repositoryHash(exchange.PromptSHA256) ||
		!repositoryHash(exchange.SchemaSHA256) || !repositoryHash(exchange.ProviderSHA256) {
		return ErrEvidenceIntegrity
	}
	if exchange.HTTPStatus == 0 {
		e.Unconfirmed++
		e.UsageKnown = false
		return nil
	}
	if exchange.HTTPStatus < 200 || exchange.HTTPStatus > 599 {
		return ErrEvidenceIntegrity
	}
	e.Responses++
	if !a.Finished || a.Usage.Unknown {
		e.UsageKnown = false
		return nil
	}
	if exchange.HTTPStatus < 200 || exchange.HTTPStatus >= 300 || a.Usage.InputTokens < 0 || a.Usage.OutputTokens < 0 || uint64(a.Usage.InputTokens) > math.MaxUint64-e.InputTokens ||
		uint64(a.Usage.OutputTokens) > math.MaxUint64-e.OutputTokens {
		return ErrEvidenceIntegrity
	}
	e.InputTokens += uint64(a.Usage.InputTokens)
	e.OutputTokens += uint64(a.Usage.OutputTokens)
	return nil
}
