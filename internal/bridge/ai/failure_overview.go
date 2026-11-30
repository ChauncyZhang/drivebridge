package ai

import (
	"context"
	"slices"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type ActionableWaitScope struct {
	Scope           FailureScope
	CredentialEpoch string
}

type ActionableWaitGroup struct {
	ID        string          `json:"id"`
	Reason    WaitReason      `json:"reason"`
	ProfileID model.ProfileID `json:"profile_id,omitempty"`
	Count     int             `json:"count"`
}

type OverviewTask struct {
	Task
	ActionableGroup string `json:"actionable_group,omitempty"`
}

type FailureOverview struct {
	Ready           bool                  `json:"ready"`
	Health          FailureHealth         `json:"health"`
	ActionableWaits []ActionableWaitGroup `json:"actionable_waits"`
	Tasks           []OverviewTask        `json:"tasks"`
}

// Read counts from all current durable waits while returning only the recent
// task details. Membership and counts use the same repository snapshot.
func (r *Repository) FailureOverview(ctx context.Context, scopes map[model.MountID]ActionableWaitScope, configID, modelEpoch string, limit int) (FailureOverview, error) {
	out := FailureOverview{Health: newFailureHealth()}
	var recent []Task
	err := r.view(ctx, func(tx *bolt.Tx) error {
		var err error
		recent, err = readRecentTasks(tx, limit)
		if err != nil {
			return err
		}
		out.Tasks = make([]OverviewTask, len(recent))
		recentByID := make(map[string]int, len(recent))
		for i, task := range recent {
			recentByID[task.ID] = i
		}
		groups := map[string]ActionableWaitGroup{}
		err = readFailureHealth(ctx, tx, &out.Health, func(t Task) {
			group := r.actionableWaitGroup(tx, t, scopes[t.Target.MountID], configID, modelEpoch)
			if group.ID == "" {
				return
			}
			group.Count = groups[group.ID].Count + 1
			groups[group.ID] = group
			if i, ok := recentByID[t.ID]; ok {
				out.Tasks[i].ActionableGroup = group.ID
			}
		})
		out.ActionableWaits = make([]ActionableWaitGroup, 0, len(groups))
		for _, group := range groups {
			out.ActionableWaits = append(out.ActionableWaits, group)
		}
		return err
	})
	if err != nil {
		return FailureOverview{}, err
	}
	if err := r.attachTargetBindings(ctx, recent); err != nil {
		return FailureOverview{}, err
	}
	for i, task := range recent {
		out.Tasks[i].Task = task
	}
	slices.SortFunc(out.ActionableWaits, func(a, b ActionableWaitGroup) int {
		if a.Reason != b.Reason {
			return strings.Compare(string(a.Reason), string(b.Reason))
		}
		return strings.Compare(string(a.ProfileID), string(b.ProfileID))
	})
	out.Ready = true
	return out, nil
}

func (r *Repository) actionableWaitGroup(tx *bolt.Tx, t Task, current ActionableWaitScope, configID, modelEpoch string) ActionableWaitGroup {
	wait := t.Wait
	if t.CancellationRequested || !waitBelongsToTask(t) {
		return ActionableWaitGroup{}
	}
	switch wait.Reason {
	case WaitCredentials, WaitPermission:
		observation := wait.Condition.Event == "capture_changed" && wait.Condition.Epoch != "" ||
			wait.Condition.Event == "receipt_observation" && passiveReceipt(t)
		if !observation || current.Scope.ConfigID != configID || current.CredentialEpoch == "" || wait.Condition.CredentialEpoch != current.CredentialEpoch {
			return ActionableWaitGroup{}
		}
		failure, found := currentTaskFailure(tx, t, current.Scope)
		if !found || !failureCorroboratesAccountWait(t, failure.Failure) {
			return ActionableWaitGroup{}
		}
		scope := current.Scope
		return ActionableWaitGroup{
			ID:     hashJSON([]any{scope.ConfigID, scope.ProfileID, scope.IdentityHash, wait.Reason}),
			Reason: wait.Reason, ProfileID: scope.ProfileID,
		}
	case WaitAIConfiguration:
		if configID == "" || modelEpoch == "" || wait.Condition.Event != "model_configuration_changed" || wait.Condition.Epoch != modelEpoch {
			return ActionableWaitGroup{}
		}
		probe := r.connectionProbeOwnedTx(tx, t) && connectionProbeShape(t, configID)
		if !probe {
			if _, found := currentTaskFailure(tx, t, current.Scope); !found || current.Scope.ConfigID != configID {
				return ActionableWaitGroup{}
			}
		}
		return ActionableWaitGroup{ID: hashJSON([]any{configID, wait.Reason}), Reason: wait.Reason}
	default:
		return ActionableWaitGroup{}
	}
}

// A newer independently captured account error can explain a wait even if
// the paged inventory has not caught up. An older or unbound capture cannot
// turn the latest different technical failure into a prompt to reauthorize.
func failureCorroboratesAccountWait(t Task, current model.OnlineFailure) bool {
	wait := t.Wait
	if externalWaitReason(current.Cause) == wait.Reason {
		return true
	}
	capture := t.Capture
	return capture != nil && capture.Expected == wait.Expected && externalWaitReason(capture.Failure.Cause) == wait.Reason &&
		!current.At.IsZero() && capture.Failure.At.After(current.At) && !capture.Failure.At.After(wait.Since)
}

func currentTaskFailure(tx *bolt.Tx, task Task, scope FailureScope) (model.AIFailure, bool) {
	if task.OriginalFailure == nil || task.OwnerKey == "" || task.EpisodeID == "" || wakeOwner(scope, task.Target) != task.OwnerKey {
		return model.AIFailure{}, false
	}
	var row FailureIntake
	err := aiGet(tx, "failure_intake", failureIntakeKey(scope, task.OwnerKey, task.EpisodeID), &row)
	ok := err == nil && row.SchemaVersion == 1 && row.Current && row.TaskID == task.ID && row.OwnerKey == task.OwnerKey &&
		row.ScopeKey == scope.key() && row.Failure.EpisodeID == task.EpisodeID
	return row.Failure, ok
}
