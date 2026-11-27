package ai

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type WaitReason string

const (
	WaitDailyBudget WaitReason = "daily_budget"
	WaitCycleBudget WaitReason = "cycle_budget"
	WaitWorker      WaitReason = "worker"
	WaitService     WaitReason = "service"
	WaitCredentials WaitReason = "credentials"
	WaitPermission  WaitReason = "permission"
	WaitObservation WaitReason = "observation"
)

type ResumeCondition struct {
	Event     string    `json:"event"`
	Epoch     string    `json:"epoch,omitempty"`
	NotBefore time.Time `json:"not_before,omitempty"`
}

// WaitState is compact diagnostic history. It retains the original budget and
// operation identity across a restart or a later authorized policy change.
type WaitState struct {
	Reason      WaitReason       `json:"reason"`
	Condition   ResumeCondition  `json:"condition"`
	TaskID      string           `json:"task_id"`
	CycleID     string           `json:"cycle_id"`
	OwnerKey    string           `json:"owner_key"`
	EpisodeID   string           `json:"episode_id"`
	Target      model.AITarget   `json:"target"`
	Expected    model.AIExpected `json:"expected"`
	ResumeState string           `json:"resume_state"`
	LastError   string           `json:"last_error"`
	Since       time.Time        `json:"since"`
	ResumedAt   time.Time        `json:"resumed_at,omitempty"`
}

// WakeEvent must be produced from the manager's current authenticated scope,
// settings and runtime observation. A model response cannot supply this event.
// A changed epoch is evidence to recapture, not permission to dispatch a write.
type WakeEvent struct {
	Scope          FailureScope
	Kind           string
	Epoch          string
	Mode           string
	MountRunning   bool
	PolicyRevision uint64
	Budgets        config.AIBudgets
}

func waitTask(t Task, reason WaitReason, condition ResumeCondition, now time.Time) Task {
	phase := t.State
	if t.Apply != nil {
		phase = "verifying"
	} else if t.Recovery != nil {
		phase = "verifying_recovery"
	}
	w := WaitState{Reason: reason, Condition: condition, TaskID: t.ID, CycleID: t.CycleID, OwnerKey: t.OwnerKey, EpisodeID: t.EpisodeID, Target: t.Target, ResumeState: phase, LastError: t.LastError, Since: now.UTC()}
	if t.Capture != nil {
		w.Expected = t.Capture.Expected
	}
	t.Wait, t.State, t.ResumeState, t.NextAt = &w, "waiting_condition", phase, time.Time{}
	return t
}

func wakeOwner(scope FailureScope, target model.AITarget) string {
	domain := ""
	switch target.Type {
	case "file_entry":
		domain = "file"
	case "directory_entry":
		domain = "directory"
	case "namespace_op":
		domain = "namespace"
	case "profile_history":
		domain = "history"
	}
	owner, err := failureOwner(scope, model.AIFailure{Target: target, Domain: domain})
	if err != nil {
		return ""
	}
	return owner
}

func waitMatches(t Task, event WakeEvent, now time.Time) bool {
	w := t.Wait
	if t.State != "waiting_condition" || w == nil || t.CancellationRequested || w.TaskID != t.ID || w.CycleID != t.CycleID || w.OwnerKey != t.OwnerKey || w.EpisodeID != t.EpisodeID || w.Target != t.Target || t.OwnerKey == "" || wakeOwner(event.Scope, t.Target) != t.OwnerKey {
		return false
	}
	if !event.MountRunning || (event.Mode != "auto" && event.Mode != "diagnose" && !passiveReceipt(t)) {
		return false
	}
	if event.Kind != w.Condition.Event && !(w.Reason == WaitDailyBudget && event.Kind == "budget_changed") {
		return false
	}
	if event.Kind == "budget_changed" && (w.Reason == WaitDailyBudget || w.Reason == WaitCycleBudget) {
		if t.BudgetStop == nil {
			return false
		}
		var limit int
		switch t.BudgetStop.Dimension {
		case "daily_calls":
			limit = event.Budgets.DailyCalls
		case "cycle_calls":
			limit = event.Budgets.CycleCalls
		case "learning_calls":
			limit = event.Budgets.LearningCalls
		default: // Candidate count and model-active time are fixed guards.
			return false
		}
		if int64(limit) <= t.BudgetStop.Limit {
			return false
		}
	} else if now.Before(w.Condition.NotBefore) {
		return false
	}
	if w.Condition.Epoch != "" && (event.Epoch == "" || event.Epoch == w.Condition.Epoch) {
		return false
	}
	return true
}

// WakeEligible never creates a task, cycle, request ID or model attempt. Active
// work returns through fresh capture; admitted operations only resume readback.
func (r *Repository) WakeEligible(ctx context.Context, event WakeEvent, now time.Time) (ids []string, err error) {
	ids = []string{}
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.db.Update(func(tx *bolt.Tx) error {
		active, err := countActiveFailureTasks(tx)
		if err != nil {
			return err
		}
		type change struct{ before, after Task }
		var changes []change
		if err := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var t Task
			if err := json.Unmarshal(raw, &t); err != nil {
				return err
			}
			if !waitMatches(t, event, now) {
				return nil
			}
			passive := passiveReceipt(t)
			if !passive {
				if event.Budgets.QueueSize < 1 || active >= event.Budgets.QueueSize {
					return nil
				}
				kind := "diagnose"
				if t.Wait.ResumeState == "learning" {
					kind = "learn_rule"
				}
				if _, _, _, err := callBudgetTx(tx, t.CycleID, kind, event.Budgets, now); err != nil {
					if errors.Is(err, ErrBudget) {
						return nil
					}
					return err
				}
				active++
			}
			old := t
			w := *t.Wait
			w.ResumedAt = now.UTC()
			t.WaitHistory = append(t.WaitHistory, w)
			t.Wait, t.ResumeState, t.NextAt = nil, "", now.UTC()
			if passive {
				t.State = w.ResumeState
			} else {
				t.State, t.Capture, t.Response, t.ValidationFeedback = "queued", nil, nil, nil
			}
			t.Revision++
			t.UpdatedAt = now.UTC()
			changes = append(changes, change{old, t})
			return nil
		}); err != nil {
			return err
		}
		for _, c := range changes {
			if err := indexTaskTx(tx, c.after, &c.before); err != nil {
				return err
			}
			if err := aiPut(tx, "tasks", c.after.ID, c.after); err != nil {
				return err
			}
			ids = append(ids, c.after.ID)
		}
		return nil
	})
	return
}
