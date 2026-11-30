package ai

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

var ErrFailurePage = errors.New("invalid AI failure page or cursor")

// FailureScope is stable across settings revisions, worker restarts and days.
// A profile-owned history repository has no fabricated mount/entry identity.
type FailureScope struct {
	ConfigID     string          `json:"config_id"`
	MountID      model.MountID   `json:"mount_id,omitempty"`
	ProfileID    model.ProfileID `json:"profile_id"`
	IdentityHash string          `json:"identity_hash"`
	RepositoryID string          `json:"repository_id,omitempty"`
}

type FailureCursor struct {
	SchemaVersion int          `json:"schema_version"`
	Scope         FailureScope `json:"scope"`
	After         uint64       `json:"after"`
	Through       uint64       `json:"through"`
	Complete      bool         `json:"complete"`
	State         string       `json:"state"`
	LastError     string       `json:"last_error,omitempty"`
	UpdatedAt     time.Time    `json:"updated_at"`
}

type FailureIntake struct {
	SchemaVersion int             `json:"schema_version"`
	ScopeKey      string          `json:"scope_key"`
	OwnerKey      string          `json:"owner_key"`
	TaskID        string          `json:"task_id"`
	Current       bool            `json:"current"`
	Failure       model.AIFailure `json:"failure"`
}

type IntakeResult struct {
	Cursor         FailureCursor `json:"cursor"`
	ChangedTaskIDs []string      `json:"changed_task_ids,omitempty"`
}

func (s FailureScope) key() string { return hashJSON(s) }

func failureIntakeKey(scope FailureScope, owner, episode string) string {
	return scope.key() + ":" + hashJSON([]string{owner, episode})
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

func failureOwner(s FailureScope, f model.AIFailure) (string, error) {
	t := f.Target
	if s.ConfigID == "" || s.ProfileID == "" || s.IdentityHash == "" || t.ProfileID != s.ProfileID || t.MountID != s.MountID {
		return "", ErrFailurePage
	}
	var object string
	var domain string
	switch t.Type {
	case "file_entry", "directory_entry":
		if s.MountID == "" || t.EntryID == "" {
			return "", ErrFailurePage
		}
		object = string(t.EntryID)
		domain = "file"
		if t.Type == "directory_entry" {
			domain = "directory"
		}
	case "namespace_op":
		if s.MountID == "" || t.NamespaceID == "" {
			return "", ErrFailurePage
		}
		object = t.NamespaceID
		domain = "namespace"
	case "profile_history":
		if s.MountID != "" || t.EntryID != "" || s.RepositoryID == "" || t.RepositoryID != s.RepositoryID {
			return "", ErrFailurePage
		}
		object = t.RepositoryID
		domain = "history"
	default:
		return "", ErrFailurePage
	}
	if f.Domain != domain {
		return "", ErrFailurePage
	}
	return hashJSON([]any{s, t.Type, object}), nil
}

func failureSource(s FailureScope, f model.AIFailure) string {
	return hashJSON([]any{s, f.Target.Type, f.Target.EntryID, f.Target.JobID, f.Target.ConflictID, f.Target.NamespaceID, f.Target.RepositoryID})
}

func failureTaskClass(f model.AIFailure) string {
	if f.Target.Type == "file_entry" && f.Target.ConflictID != "" {
		return "conflict"
	}
	return f.Failure.Cause
}

func (r *Repository) FailureCursor(ctx context.Context, scope FailureScope) (cursor FailureCursor, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	cursor.SchemaVersion = 1
	err = r.view(ctx, func(tx *bolt.Tx) error {
		err := aiGet(tx, "failure_cursors", scope.key(), &cursor)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err == nil && cursor.SchemaVersion != 1 {
			return ErrFailurePage
		}
		return err
	})
	return
}

func (r *Repository) FailureInventory(ctx context.Context, scope FailureScope) (rows []FailureIntake, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		prefix := scope.key() + ":"
		c := tx.Bucket([]byte("failure_intake")).Cursor()
		for k, _ := c.Seek([]byte(prefix)); k != nil && strings.HasPrefix(string(k), prefix); k, _ = c.Next() {
			var row FailureIntake
			if err := aiGet(tx, "failure_intake", string(k), &row); err != nil {
				return err
			}
			if row.SchemaVersion != 1 {
				return ErrFailurePage
			}
			rows = append(rows, row)
		}
		return nil
	})
	return
}

func (r *Repository) countActiveFailureTasks(tx *bolt.Tx, excluded string) (int, error) {
	n := 0
	err := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
		var t Task
		if err := json.Unmarshal(raw, &t); err != nil {
			return err
		}
		if t.ID == excluded {
			return nil
		}
		active, err := r.activeTaskAdmissionTx(tx, t)
		if err != nil {
			return err
		}
		if active {
			n++
		}
		return nil
	})
	return n, err
}

// Intake and cursor acceptance are one runner transaction. The worker retains
// its source rows, so a lost acknowledgment can safely deliver the page again.
// A zero limit records evidence without assigning active queue slots.
func (r *Repository) AcceptFailurePage(ctx context.Context, scope FailureScope, page model.AIFailurePage, limit int) (IntakeResult, error) {
	return r.acceptFailurePage(ctx, scope, page, limit, nil, false)
}

// ObserveRetainedFailurePage advances the original cursor and invalidates
// superseded owners without assigning new tasks to the retained repository.
func (r *Repository) ObserveRetainedFailurePage(ctx context.Context, scope FailureScope, page model.AIFailurePage) (IntakeResult, error) {
	if r.protection == nil || r.protection.chargeFence == nil || r.budgetAdmission == nil {
		return IntakeResult{}, ErrRepositoryProtectionRequired
	}
	return r.acceptFailurePage(ctx, scope, page, 0, nil, true)
}

// Only the authenticated mount observer supplies a current scope and local
// revalidation. Publication of the deadline shares the source cursor commit.
func (r *Repository) AcceptFailurePageWithCooldown(ctx context.Context, scope FailureScope, page model.AIFailurePage, cooldown SharedCooldownScope, observedAt time.Time, confirm func(context.Context) bool) (IntakeResult, error) {
	if confirm == nil || cooldown.failureScope != scope || observedAt.IsZero() {
		return IntakeResult{}, ErrFailurePage
	}
	return r.acceptFailurePage(ctx, scope, page, 0, &sharedCooldownObservation{scope: cooldown, at: observedAt, confirm: confirm}, false)
}

func (r *Repository) acceptFailurePage(ctx context.Context, scope FailureScope, page model.AIFailurePage, limit int, observation *sharedCooldownObservation, retained bool) (result IntakeResult, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	if err = r.checkFailureScope(scope); err != nil {
		return
	}
	if scope.ConfigID == "" || scope.ProfileID == "" || scope.IdentityHash == "" || scope.MountID == "" && scope.RepositoryID == "" || scope.MountID != "" && scope.RepositoryID != "" || limit < 0 || limit > 1000 || page.SchemaVersion != 1 || page.MountID != scope.MountID || page.ProfileID != scope.ProfileID || page.IdentityHash != scope.IdentityHash || len(page.Items)+len(page.Removed) > 500 {
		return result, ErrFailurePage
	}
	type event struct {
		fact    model.AIFailure
		removed bool
		owner   string
	}
	var events []event
	seen := map[uint64]bool{}
	for i, group := range [][]model.AIFailure{page.Items, page.Removed} {
		last := page.After
		for _, f := range group {
			owner, e := failureOwner(scope, f)
			if e != nil || f.SchemaVersion != 1 || f.EpisodeID == "" || f.EvidenceHash == "" || f.Seq <= last || f.Seq > page.Next || seen[f.Seq] {
				return result, ErrFailurePage
			}
			seen[f.Seq], last = true, f.Seq
			events = append(events, event{f, i == 1, owner})
		}
	}
	if page.Indexing && (page.Done || len(events) != 0) || !page.Indexing && (page.Next < page.After || page.Next > page.Through || page.Done && page.Next != page.Through || !page.Done && page.Next == page.After) {
		return result, ErrFailurePage
	}
	sort.Slice(events, func(i, j int) bool { return events[i].fact.Seq < events[j].fact.Seq })
	err = r.update(ctx, func(tx *bolt.Tx) error {
		var cursor FailureCursor
		e := aiGet(tx, "failure_cursors", scope.key(), &cursor)
		if e != nil && !errors.Is(e, ErrNotFound) {
			return e
		}
		if e == nil && cursor.SchemaVersion != 1 {
			return ErrFailurePage
		}
		if page.After < cursor.After && page.Next <= cursor.After && page.Through <= cursor.Through {
			result.Cursor = cursor
			return nil
		}
		if page.After != cursor.After || !page.Indexing && !cursor.Complete && cursor.Through != 0 && cursor.Through != page.Through {
			return ErrFailurePage
		}
		now := time.Now().UTC()
		cursor.SchemaVersion, cursor.UpdatedAt, cursor.Scope = 1, now, scope
		if page.Indexing {
			cursor.State, cursor.Complete, cursor.Through = "indexing", false, 0
			result.Cursor = cursor
			return aiPut(tx, "failure_cursors", scope.key(), cursor)
		}
		active := 0
		var shared map[string]sharedCooldownRecord
		if observation != nil {
			shared = map[string]sharedCooldownRecord{}
		}
		if limit > 0 {
			active, e = r.countActiveFailureTasks(tx, "")
			if e != nil {
				return e
			}
		}
		for _, item := range events {
			if err := ctx.Err(); err != nil {
				return err
			}
			f := item.fact
			key := failureIntakeKey(scope, item.owner, f.EpisodeID)
			var row FailureIntake
			e := aiGet(tx, "failure_intake", key, &row)
			if e != nil && !errors.Is(e, ErrNotFound) {
				return e
			}
			if e == nil && row.SchemaVersion != 1 {
				return ErrFailurePage
			}
			if e == nil && row.Failure.Seq >= f.Seq {
				continue
			}
			if item.removed && errors.Is(e, ErrNotFound) {
				continue
			}
			var task Task
			if row.TaskID != "" {
				if err := aiGet(tx, "tasks", row.TaskID, &task); err != nil {
					return err
				}
			}
			if item.removed {
				// A different live source (e.g. conflict replacing upload) owns
				// the episode now; its current inventory must remain visible.
				if failureSource(scope, row.Failure) != failureSource(scope, f) {
					continue
				}
				row.Current, row.Failure = false, f
				wasActive, err := r.activeTaskAdmissionTx(tx, task)
				if err != nil {
					return err
				}
				wasActive = limit > 0 && wasActive
				changed, err := parkFailureTaskTx(tx, &task, now)
				if err != nil {
					return err
				}
				if changed {
					if wasActive {
						active--
					}
					result.ChangedTaskIDs = append(result.ChangedTaskIDs, task.ID)
				}
			} else {
				if observation != nil {
					observation.add(shared, f)
				}
				source := failureSource(scope, f)
				if previous := tx.Bucket([]byte("failure_sources")).Get([]byte(source)); previous != nil && string(previous) != key {
					var prior FailureIntake
					if err := aiGet(tx, "failure_intake", string(previous), &prior); err != nil {
						return err
					}
					prior.Current = false
					var priorTask Task
					if err := aiGet(tx, "tasks", prior.TaskID, &priorTask); err != nil {
						return err
					}
					wasActive, err := r.activeTaskAdmissionTx(tx, priorTask)
					if err != nil {
						return err
					}
					wasActive = limit > 0 && wasActive
					changed, err := parkFailureTaskTx(tx, &priorTask, now)
					if err != nil {
						return err
					}
					if changed {
						if wasActive {
							active--
						}
						result.ChangedTaskIDs = append(result.ChangedTaskIDs, priorTask.ID)
					}
					if err := aiPut(tx, "failure_intake", string(previous), prior); err != nil {
						return err
					}
				}
				if retained && task.ID == "" {
					continue
				}
				row = FailureIntake{SchemaVersion: 1, ScopeKey: scope.key(), OwnerKey: item.owner, TaskID: task.ID, Current: true, Failure: f}
				if task.ID == "" {
					state := "waiting_slot"
					if f.Target.Type == "profile_history" {
						state = "waiting_maintenance"
					} else if active < limit {
						state = "queued"
						active++
					}
					task = Task{ID: uuid.NewString(), Revision: 1, OwnerKey: item.owner, EpisodeID: f.EpisodeID, Target: f.Target, Failure: failureTaskClass(f), InputHash: f.EvidenceHash, CycleID: hashJSON([]string{item.owner, f.EpisodeID}), State: state, CreatedAt: now, UpdatedAt: now, NextAt: f.NotBefore}
					original := f
					task.OriginalFailure = &original
					if err := indexTaskTx(tx, task, nil); err != nil {
						return err
					}
					if err := aiPut(tx, "tasks", task.ID, task); err != nil {
						return err
					}
					if err := r.recordNativeTaskCreationTx(tx, task); err != nil {
						return err
					}
					row.TaskID = task.ID
				} else if !retained && !terminal(task.State) && task.Capture == nil && task.Apply == nil && task.Recovery == nil {
					old := task
					// A bound task's raw target is part of its immutable evidence
					// archive. Worker routing uses the authenticated ActionTarget.
					if task.TargetBinding == "" {
						task.Target = f.Target
					}
					task.Failure, task.InputHash = failureTaskClass(f), f.EvidenceHash
					if task.State == "waiting_slot" || task.State == "waiting_recheck" {
						task.NextAt = f.NotBefore
					}
					if task.State == "waiting_recheck" {
						task.State = "waiting_slot"
						if active < limit {
							task.State = "queued"
							active++
						}
					}
					task.Revision, task.UpdatedAt = task.Revision+1, now
					if err := indexTaskTx(tx, task, &old); err != nil {
						return err
					}
					if err := aiPut(tx, "tasks", task.ID, task); err != nil {
						return err
					}
					result.ChangedTaskIDs = append(result.ChangedTaskIDs, task.ID)
				}
				if err := tx.Bucket([]byte("failure_sources")).Put([]byte(source), []byte(key)); err != nil {
					return err
				}
			}
			if err := aiPut(tx, "failure_intake", key, row); err != nil {
				return err
			}
		}
		if len(shared) > 0 && observation.confirm(ctx) {
			if err := extendSharedCooldowns(tx, shared); err != nil {
				return err
			}
		}
		cursor.After, cursor.Through, cursor.Complete = page.Next, page.Through, page.Done
		cursor.State, cursor.LastError = "scanning", ""
		if page.Done {
			cursor.State = "ready"
		}
		result.Cursor = cursor
		return aiPut(tx, "failure_cursors", scope.key(), cursor)
	})
	return
}

// Inventory changes can stop new planning, but never manufacture a successful
// repair or discard an admitted mutation's observation state.
func parkFailureTaskTx(tx *bolt.Tx, task *Task, now time.Time) (bool, error) {
	if terminal(task.State) || task.State == "waiting_recheck" || task.Apply != nil || task.Recovery != nil {
		return false, nil
	}
	old := *task
	task.State, task.Revision, task.UpdatedAt = "waiting_recheck", task.Revision+1, now
	if err := indexTaskTx(tx, *task, &old); err != nil {
		return false, err
	}
	if err := aiPut(tx, "tasks", task.ID, *task); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Repository) PromoteFailureWaiting(ctx context.Context, limit int, observedScopes []FailureScope) error {
	return r.promoteFailureWaiting(ctx, limit, observedScopes, false)
}

// PromoteRetainedFailureWaiting reclaims slots for tasks already owned by the
// original repository. It requires a complete, matching original observation.
func (r *Repository) PromoteRetainedFailureWaiting(ctx context.Context, limit int, observedScopes []FailureScope) error {
	if r.protection == nil || r.protection.chargeFence == nil || r.budgetAdmission == nil {
		return ErrRepositoryProtectionRequired
	}
	return r.promoteFailureWaiting(ctx, limit, observedScopes, true)
}

func (r *Repository) promoteFailureWaiting(ctx context.Context, limit int, observedScopes []FailureScope, retained bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if limit < 1 || limit > 1000 {
		return ErrQueueFull
	}
	scopes := make(map[model.MountID]FailureScope, len(observedScopes))
	for _, scope := range observedScopes {
		if err := r.checkFailureScope(scope); err != nil {
			return err
		}
		scopes[scope.MountID] = scope
	}
	return r.update(ctx, func(tx *bolt.Tx) error {
		const nextDomainKey = "failure_admission_next_domain_v1"
		domains := [...]string{"file_entry", "directory_entry", "namespace_op"}
		waiting := [len(domains)][]Task{}
		var releasedSlots, queuedEvaluations []Task
		now := time.Now().UTC()
		active, remaining, remainingEvaluations := 0, 0, 0
		if err := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var t Task
			if err := json.Unmarshal(raw, &t); err != nil {
				return err
			}
			activeSlot, err := r.activeTaskAdmissionTx(tx, t)
			if err != nil {
				return err
			}
			if activeSlot {
				// Older versions assigned some slots before the producer's cooldown elapsed.
				if legacyCoolingFailure(t, now) {
					releasedSlots = append(releasedSlots, t)
				} else {
					active++
					if evaluationTask(t) && untouchedQueuedDiagnostic(t) && t.Completed == nil && t.CompletedRecovery == nil &&
						len(t.Previous) == 0 && len(t.RecoveryHistory) == 0 {
						queuedEvaluations = append(queuedEvaluations, t)
					}
				}
			}
			scope, observed := scopes[t.Target.MountID]
			if !observed || t.CancellationRequested || t.NextAt.After(now) || t.OriginalFailure == nil ||
				t.OwnerKey == "" || wakeOwner(scope, t.OriginalFailure.Target) != t.OwnerKey {
				return nil
			}
			admitted, err := r.nativeTaskAdmittedTx(tx, t)
			if err != nil {
				return err
			}
			if admitted && t.State != "waiting_slot" || !admitted && !r.canReadmitOriginalIntakeTx(tx, t, scope) {
				return nil
			}
			if retained && !r.retainedBacklogReadyTx(tx, t, scope, now) {
				return nil
			}
			if i := slices.Index(domains[:], t.Target.Type); i >= 0 {
				waiting[i] = append(waiting[i], t)
				remaining++
				if evaluationTask(t) {
					remainingEvaluations++
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if production := remaining - remainingEvaluations; production > 0 {
			// An untouched evaluation has not captured content or committed
			// a request. Return only the slots needed by current production.
			needed := min(len(queuedEvaluations), max(0, active+min(limit, production)-limit))
			releasedSlots = append(releasedSlots, queuedEvaluations[:needed]...)
			active -= needed
		}
		for _, old := range releasedSlots {
			task := old
			task.State, task.Revision, task.UpdatedAt = "waiting_slot", task.Revision+1, now
			if err := indexTaskTx(tx, task, &old); err != nil {
				return err
			}
			if err := aiPut(tx, "tasks", task.ID, task); err != nil {
				return err
			}
		}
		if active >= limit || remaining == 0 {
			return ctx.Err()
		}
		var next int
		if err := aiGet(tx, "meta", nextDomainKey, &next); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if next < 0 || next >= len(domains) {
			return ErrFailurePage
		}
		for _, group := range waiting {
			sort.Slice(group, func(i, j int) bool {
				if a, b := evaluationTask(group[i]), evaluationTask(group[j]); a != b {
					return !a
				}
				if group[i].CreatedAt.Equal(group[j].CreatedAt) {
					return group[i].ID < group[j].ID
				}
				return group[i].CreatedAt.Before(group[j].CreatedAt)
			})
		}
		// Record the next turn in the same transaction as admission. A
		// single freed slot keeps rotating even across manager restarts.
		for active < limit && remaining > 0 {
			i := next
			next = (next + 1) % len(domains)
			if len(waiting[i]) == 0 {
				continue
			}
			task := waiting[i][0]
			isEvaluation := evaluationTask(task)
			if isEvaluation && remaining > remainingEvaluations {
				continue
			}
			waiting[i] = waiting[i][1:]
			old := task
			admitted, err := r.nativeTaskAdmittedTx(tx, task)
			if err != nil {
				return err
			}
			if !admitted {
				if err := r.recordNativeTaskOriginTx(tx, task.ID, originalTaskAdopted); err != nil {
					return err
				}
			}
			task.State, task.Revision, task.UpdatedAt = "queued", task.Revision+1, now
			if isEvaluation && evaluationModelPhase(old.ResumeState) && old.Capture != nil && old.Apply == nil && old.Recovery == nil {
				task.State, task.ResumeState = old.ResumeState, ""
			}
			if err := indexTaskTx(tx, task, &old); err != nil {
				return err
			}
			if err := aiPut(tx, "tasks", task.ID, task); err != nil {
				return err
			}
			active++
			remaining--
			if isEvaluation {
				remainingEvaluations--
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return aiPut(tx, "meta", nextDomainKey, next)
	})
}

func (r *Repository) retainedBacklogReadyTx(tx *bolt.Tx, task Task, scope FailureScope, now time.Time) bool {
	if task.Apply != nil || task.Recovery != nil || task.Receipt != nil || task.Completed != nil ||
		task.CompletedRecovery != nil || task.Wait != nil || len(task.Previous) != 0 || len(task.RecoveryHistory) != 0 {
		return false
	}
	if (task.Capture != nil || task.Response != nil) && !evaluationTask(task) {
		return false
	}
	return r.retainedOriginalIntakeReadyTx(tx, task, scope, now)
}

func (r *Repository) retainedOriginalIntakeReadyTx(tx *bolt.Tx, task Task, scope FailureScope, now time.Time) bool {
	fresh, ok := r.originalIntakeObservationTx(tx, task, scope)
	return ok && fresh.Target == task.Target && task.OriginalFailure.Target == task.Target &&
		!now.Before(fresh.NotBefore) && !now.Before(RetryAfterDeadline(fresh.Failure))
}

func legacyCoolingFailure(t Task, now time.Time) bool {
	return untouchedQueuedDiagnostic(t) && t.NextAt.After(now) && t.NextAt.Equal(t.OriginalFailure.NotBefore)
}

func untouchedQueuedDiagnostic(t Task) bool {
	return t.State == "queued" && !t.CancellationRequested && t.OwnerKey != "" && t.OriginalFailure != nil &&
		t.Capture == nil && t.Response == nil && t.Apply == nil && t.Recovery == nil && t.Receipt == nil &&
		t.Wait == nil && t.ResumeState == ""
}

func (r *Repository) activeTaskAdmissionTx(tx *bolt.Tx, task Task) (bool, error) {
	if !activeAdmission(task) {
		return false, nil
	}
	if r.protection == nil || r.protection.chargeFence == nil || r.connectionProbeOwnedTx(tx, task) {
		return true, nil
	}
	return r.nativeTaskAdmittedTx(tx, task)
}

// canReadmitOriginalIntakeTx is used only after a current authenticated
// producer completes its scan. Match the original task's durable source and
// current episode before assigning a slot for fresh capture.
func (r *Repository) canReadmitOriginalIntakeTx(tx *bolt.Tx, task Task, scope FailureScope) bool {
	if task.State != "queued" && task.State != "waiting_slot" ||
		task.Capture != nil || task.Response != nil || task.Apply != nil ||
		task.Recovery != nil || task.Receipt != nil || task.Wait != nil || len(task.Previous) != 0 ||
		len(task.RecoveryHistory) != 0 {
		return false
	}
	_, ok := r.originalIntakeObservationTx(tx, task, scope)
	return ok
}

func (r *Repository) originalIntakeObservationTx(tx *bolt.Tx, task Task, scope FailureScope) (model.AIFailure, bool) {
	if r.protection == nil || r.protection.chargeFence == nil || !r.protection.boundTarget(task.Target) ||
		task.CancellationRequested || r.checkFailureScope(scope) != nil {
		return model.AIFailure{}, false
	}
	fresh, ok := currentTaskFailure(tx, task, scope)
	if !ok || fresh.SourceBinding == "" || fresh.SourceBinding != task.OriginalFailure.SourceBinding ||
		fresh.Generation != task.OriginalFailure.Generation || fresh.EvidenceHash != task.InputHash {
		return model.AIFailure{}, false
	}
	var cursor FailureCursor
	if aiGet(tx, "failure_cursors", scope.key(), &cursor) != nil || cursor.Scope != scope ||
		!cursor.Complete || cursor.State != "ready" || cursor.After < fresh.Seq {
		return model.AIFailure{}, false
	}
	source := tx.Bucket([]byte("failure_sources")).Get([]byte(failureSource(scope, fresh)))
	return fresh, string(source) == failureIntakeKey(scope, task.OwnerKey, task.EpisodeID)
}
