package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

var ErrTaskChanged = errors.New("AI task revision changed")
var ErrNotFound = errors.New("AI record not found")

type Task struct {
	connectionProbe       bool
	retainedProgress      *model.AIRecoveryProgress
	TargetBinding         string `json:"target_binding,omitempty"`
	targetBinding         *taskTargetBinding
	EvidenceArchive       string                      `json:"evidence_archive,omitempty"`
	OriginalFailure       *model.AIFailure            `json:"original_failure,omitempty"`
	Resolution            *ResolutionProof            `json:"resolution,omitempty"`
	ResolvedFrom          string                      `json:"resolved_from,omitempty"`
	Wait                  *WaitState                  `json:"wait,omitempty"`
	WaitHistory           []WaitState                 `json:"wait_history,omitempty"`
	OutputCorrections     int                         `json:"output_corrections,omitempty"`
	OwnerKey              string                      `json:"owner_key,omitempty"`
	EpisodeID             string                      `json:"episode_id,omitempty"`
	RuleResolvedFrom      string                      `json:"rule_resolved_from,omitempty"`
	RuleResolution        *model.AIRuleResolution     `json:"rule_resolution,omitempty"`
	ValidationFeedback    *model.AIValidationFeedback `json:"validation_feedback,omitempty"`
	BudgetStop            *BudgetLimit                `json:"budget_stop,omitempty"`
	CancellationRequested bool                        `json:"cancellation_requested,omitempty"`
	ResumeState           string                      `json:"resume_state,omitempty"`
	Losses                []string                    `json:"losses,omitempty"`
	Replans               int                         `json:"replans,omitempty"`
	ProposalRetries       int                         `json:"proposal_retries,omitempty"`
	RecoveryHistory       []model.AICompletedRecovery `json:"recovery_history,omitempty"`
	Previous              []model.AIActionResult      `json:"previous,omitempty"`
	VerifyUntil           time.Time                   `json:"verify_until,omitempty"`
	Rules                 []model.AIRuleRecord        `json:"rules,omitempty"`
	CompletedRecovery     *model.AICompletedRecovery  `json:"completed_recovery,omitempty"`
	ID                    string                      `json:"id"`
	Revision              uint64                      `json:"revision"`
	Target                model.AITarget              `json:"target"`
	Failure               string                      `json:"failure"`
	InputHash             string                      `json:"input_hash"`
	CycleID               string                      `json:"cycle_id"`
	State                 string                      `json:"state"`
	LastError             string                      `json:"last_error"`
	Failures              int                         `json:"failures"`
	Completed             *model.AICompletedRepair    `json:"completed,omitempty"`
	Summary               string                      `json:"summary"`
	Capture               *model.AICapture            `json:"capture,omitempty"`
	Response              *model.AIResponse           `json:"response,omitempty"`
	Apply                 *model.AIApplyRequest       `json:"apply,omitempty"`
	Receipt               *model.AIApplyReceipt       `json:"receipt,omitempty"`
	Recovery              *model.AIRecoveryRequest    `json:"recovery,omitempty"`
	CreatedAt             time.Time                   `json:"created_at"`
	UpdatedAt             time.Time                   `json:"updated_at"`
	NextAt                time.Time                   `json:"next_at"`

	RecoveryCompletion *model.AIRetiredRecoveryCompletion `json:"recovery_completion,omitempty"`
}
type Repository struct {
	db                *bolt.DB
	dir               string
	protection        *repositoryProtection
	fileIdentity      string
	fileInfo          os.FileInfo
	expectedBootstrap *RepositoryBootstrap
	budgetAdmission   BudgetAdmission
	retainedStore     *RetainedStore
}

var aiBuckets = []string{"meta", "tasks", "task_keys", "budgets", "attempts", technicalDiagnosesBucket, sharedCooldownBucket, "registry", "rule_candidates", "notifications", "pins", "due_tasks", "task_order", "failure_intake", "failure_cursors", "failure_sources", "failure_history_sources", "resolution_checks"}

func OpenRepository(dir string) (*Repository, error) {
	return openRepository(context.Background(), dir, nil, RepositoryOptions{})
}
func initializeRepositoryTx(tx *bolt.Tx, floor string) error {
	for _, name := range aiBuckets {
		if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
			return err
		}
	}
	meta := tx.Bucket([]byte("meta"))
	if meta.Get([]byte("task_index_v2")) == nil {
		for _, name := range []string{"due_tasks", "task_order"} {
			if er := tx.DeleteBucket([]byte(name)); er != nil {
				return er
			}
			if _, er := tx.CreateBucket([]byte(name)); er != nil {
				return er
			}
		}
		if er := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
			var t Task
			if er := json.Unmarshal(raw, &t); er != nil {
				return er
			}
			return indexTaskTx(tx, t, nil)
		}); er != nil {
			return er
		}
		if er := meta.Put([]byte("task_index_v2"), []byte("1")); er != nil {
			return er
		}
	}
	return meta.Put([]byte("schema_version"), []byte(floor))
}
func (r *Repository) Close() error { return r.db.Close() }
func (r *Repository) Cancel(ctx context.Context, id string) (Task, error) {
	return r.cancel(ctx, id, 0, false)
}

// CancelOriginalBeforeDispatch preserves the task's original identity. The
// revision and missing dispatch intents are checked in the same transaction.
func (r *Repository) CancelOriginalBeforeDispatch(ctx context.Context, id string, revision uint64) (Task, error) {
	if r.protection == nil || r.protection.chargeFence == nil {
		return Task{}, ErrRepositoryProtectionRequired
	}
	if revision == 0 {
		return Task{}, model.ErrVersionChanged
	}
	return r.cancel(ctx, id, revision, false)
}

func (r *Repository) CancelOriginalAfterIssue(ctx context.Context, id string, revision uint64) (Task, error) {
	if revision == 0 {
		return Task{}, model.ErrVersionChanged
	}
	return r.cancel(ctx, id, revision, true)
}

func (r *Repository) cancel(ctx context.Context, id string, revision uint64, issuedOnly bool) (t Task, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		if er := aiGet(tx, "tasks", id, &t); er != nil {
			return er
		}
		if revision != 0 && t.Revision != revision {
			return model.ErrVersionChanged
		}
		if terminal(t.State) {
			return nil
		}
		unissued := false
		if issuedOnly || revision != 0 && (t.Apply != nil || t.Recovery != nil) {
			row, present, err := r.retainedDispatchTx(tx, t)
			if err != nil {
				return err
			}
			if !present || row.Issued != issuedOnly {
				return model.ErrUnknownResult
			}
			if issuedOnly && t.CancellationRequested {
				return nil
			}
			unissued = !row.Issued
		}
		old := t
		t.State = "canceled"
		t.CancellationRequested = true
		if !unissued && t.Recovery != nil {
			t.State = "verifying_recovery"
			t.VerifyUntil = time.Now().Add(5 * time.Minute)
		} else if !unissued && t.Apply != nil {
			t.State = "verifying"
		}
		t.NextAt = time.Time{}
		t.Revision++
		t.UpdatedAt = time.Now().UTC()
		if er := indexTaskTx(tx, t, &old); er != nil {
			return er
		}
		return aiPut(tx, "tasks", id, t)
	})
	return
}
func hashBytes(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
func hashJSON(value any) string   { raw, _ := json.Marshal(value); return hashBytes(raw) }
func aiPut(tx *bolt.Tx, bucket, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if bucket == "tasks" {
		raw, err = preserveTaskMetadata(tx.Bucket([]byte(bucket)).Get([]byte(key)), raw)
		if err != nil {
			return err
		}
	}
	return tx.Bucket([]byte(bucket)).Put([]byte(key), raw)
}
func aiGet(tx *bolt.Tx, bucket, key string, value any) error {
	raw := tx.Bucket([]byte(bucket)).Get([]byte(key))
	if raw == nil {
		return ErrNotFound
	}
	return json.Unmarshal(raw, value)
}
func (r *Repository) Enqueue(ctx context.Context, target model.AITarget, failure, inputHash string) (task Task, err error) {
	return r.EnqueueWithLimit(ctx, target, failure, inputHash, 20)
}
func (r *Repository) EnqueueWithLimit(ctx context.Context, target model.AITarget, failure, inputHash string, limit int) (task Task, err error) {
	if r.protection != nil && !r.protection.boundTarget(target) {
		return task, model.ErrIdentityChanged
	}
	if limit < 1 || limit > 1000 {
		return task, ErrQueueFull
	}
	if err = ctx.Err(); err != nil {
		return
	}
	key := hashJSON([]any{target, failure, inputHash})
	err = r.update(ctx, func(tx *bolt.Tx) error {
		index := tx.Bucket([]byte("task_keys"))
		if id := index.Get([]byte(key)); id != nil {
			return aiGet(tx, "tasks", string(id), &task)
		}
		pending, err := r.countActiveFailureTasks(tx, "")
		if err != nil {
			return err
		}
		if pending >= limit {
			return ErrQueueFull
		}
		now := time.Now().UTC()
		cycle := hashJSON([]any{target.MountID, target.EntryID, target.DiagnosticCycle})
		task = Task{ID: uuid.NewString(), Revision: 1, Target: target, Failure: failure, InputHash: inputHash, CycleID: cycle, State: "queued", CreatedAt: now, UpdatedAt: now}
		if err := aiPut(tx, "tasks", task.ID, task); err != nil {
			return err
		}
		if er := indexTaskTx(tx, task, nil); er != nil {
			return er
		}
		if err := r.recordNativeTaskCreationTx(tx, task); err != nil {
			return err
		}
		return index.Put([]byte(key), []byte(task.ID))
	})
	return
}

var ErrQueueFull = errors.New("AI queue full")

func terminal(state string) bool {
	switch state {
	case "completed", "canceled", "stopped", "stale", "resolved_by_rule", "resolved_by_followup":
		return true
	}
	return false
}
func (r *Repository) Task(ctx context.Context, id string) (Task, error) {
	task, _, err := r.taskWithRaw(ctx, id)
	return task, err
}

func (r *Repository) taskWithRaw(ctx context.Context, id string) (t Task, original []byte, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		original = append([]byte(nil), tx.Bucket([]byte("tasks")).Get([]byte(id))...)
		return aiGet(tx, "tasks", id, &t)
	})
	if err == nil && t.TargetBinding != "" {
		err = r.loadTargetBinding(ctx, &t)
		if err == nil {
			err = r.view(ctx, func(tx *bolt.Tx) error {
				if !bytes.Equal(original, tx.Bucket([]byte("tasks")).Get([]byte(id))) {
					return ErrTaskChanged
				}
				return nil
			})
		}
	}
	return
}
func (r *Repository) Tasks(ctx context.Context) (tasks []Task, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	tasks = []Task{}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
			var t Task
			if err := json.Unmarshal(raw, &t); err != nil {
				return err
			}
			tasks = append(tasks, t)
			return nil
		})
	})
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.Before(tasks[j].CreatedAt) })
	if err == nil {
		err = r.attachTargetBindings(ctx, tasks)
	}
	return
}
func (r *Repository) SaveTask(ctx context.Context, t Task) (Task, error) {
	return r.saveTask(ctx, t, config.DefaultAISettings().Budgets.QueueSize)
}

func (r *Repository) saveTask(ctx context.Context, t Task, queueLimit int) (Task, error) {
	if err := ctx.Err(); err != nil {
		return t, err
	}
	err := r.update(ctx, func(tx *bolt.Tx) error {
		var old Task
		if err := aiGet(tx, "tasks", t.ID, &old); err != nil {
			return err
		}
		if old.Revision != t.Revision || old.Target != t.Target || terminal(old.State) || old.TargetBinding != t.TargetBinding || old.TargetBinding != "" && (old.CycleID != t.CycleID || old.EvidenceArchive != t.EvidenceArchive) {
			return ErrTaskChanged
		}
		if r.connectionProbeOwnedTx(tx, old) && (old.CycleID != t.CycleID || old.InputHash != t.InputHash || old.EvidenceArchive != t.EvidenceArchive || !connectionProbeShape(t, r.protection.scope.ConfigID)) {
			return ErrTaskChanged
		}
		now := time.Now().UTC()
		if !activeAdmission(old) && activeAdmission(t) {
			if queueLimit < 0 || queueLimit > 1000 {
				return ErrQueueFull
			}
			available := false
			if queueLimit > 0 {
				active, err := r.countActiveFailureTasks(tx, "")
				if err != nil {
					return err
				}
				available = active < queueLimit
			}
			if !available {
				// Retain the original observation so the runner will check
				// its receipt and current policy again when a slot opens.
				t = old
				t.NextAt = now.Add(10 * time.Second)
			}
		}
		t.Revision++
		t.UpdatedAt = now
		if err := r.recordRetainedDispatchTx(tx, old, t, now); err != nil {
			return err
		}
		if er := indexTaskTx(tx, t, &old); er != nil {
			return er
		}
		return aiPut(tx, "tasks", t.ID, t)
	})
	return t, err
}
func (r *Repository) PutArtifact(ctx context.Context, raw []byte) (string, error) {
	ctx, admission, err := r.AdmitHistoryReferences(ctx)
	if err != nil {
		return "", err
	}
	defer admission()
	if err := r.view(ctx, func(*bolt.Tx) error { return nil }); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(raw) > 8<<20 {
		return "", errors.New("AI artifact too large")
	}
	id := hashBytes(raw)
	dir := filepath.Join(r.dir, "artifacts")
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, id)
	if err := platform.CheckNoSymlinks(path); err != nil {
		return "", err
	}
	if old, err := os.ReadFile(path); err == nil {
		if hashBytes(old) != id {
			return "", errors.New("AI artifact integrity mismatch")
		}
		return id, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".artifact-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	if err = platform.SecurePrivate(f.Name(), false); err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = platform.ReplaceSharedFile(f.Name(), path)
	}
	if err == nil {
		err = platform.SyncDir(dir)
	}
	return id, err
}
func (r *Repository) Artifact(ctx context.Context, id string) ([]byte, error) {
	if err := r.view(ctx, func(*bolt.Tx) error { return nil }); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(id) != 64 {
		return nil, ErrNotFound
	}
	if _, err := hex.DecodeString(id); err != nil {
		return nil, ErrNotFound
	}
	path := filepath.Join(r.dir, "artifacts", id)
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if hashBytes(raw) != id {
		return nil, errors.New("AI artifact integrity mismatch")
	}
	return raw, nil
}

func passiveReceipt(t Task) bool {
	if t.State == "waiting_condition" && t.Wait != nil {
		return t.Apply != nil && t.Wait.ResumeState == "verifying" || t.Recovery != nil && t.Wait.ResumeState == "verifying_recovery"
	}
	repair := t.Apply != nil && (t.State == "verifying" || t.State == "learning" || t.State == "waiting_worker" && (t.ResumeState == "verifying" || t.ResumeState == "learning" || t.ResumeState == "executing"))
	recovery := t.Recovery != nil && (t.State == "verifying_recovery" || t.State == "learning" || t.State == "waiting_worker" && (t.ResumeState == "verifying_recovery" || t.ResumeState == "learning" || t.ResumeState == "executing_recovery"))
	return repair || recovery
}

// PassiveReceipt identifies original-operation observation independently of
// current model settings. It never authorizes a new mutation or model call.
func PassiveReceipt(t Task) bool { return passiveReceipt(t) }
func activeAdmission(t Task) bool {
	return !terminal(t.State) && !passiveReceipt(t) && t.State != "waiting_worker" && !parkedFailure(t.State)
}

func parkedFailure(state string) bool {
	return state == "waiting_slot" || state == "waiting_recheck" || state == "waiting_maintenance" || state == "waiting_condition"
}

func evaluationTask(t Task) bool {
	return t.OriginalFailure != nil && t.OriginalFailure.Evaluation
}

func dueKey(t Task) string {
	at := max(int64(0), t.UpdatedAt.UnixNano())
	if !t.NextAt.IsZero() {
		at = max(0, t.NextAt.UnixNano())
	}
	return fmt.Sprintf("%020d:%s", at, t.ID)
}
func orderKey(t Task) string { return fmt.Sprintf("%020d:%s", max(0, t.CreatedAt.UnixNano()), t.ID) }
func indexTaskTx(tx *bolt.Tx, t Task, old *Task) error {
	due := tx.Bucket([]byte("due_tasks"))
	if old != nil {
		if er := due.Delete([]byte(dueKey(*old))); er != nil {
			return er
		}
	}
	if !terminal(t.State) && !parkedFailure(t.State) {
		if er := due.Put([]byte(dueKey(t)), []byte(t.ID)); er != nil {
			return er
		}
	}
	return tx.Bucket([]byte("task_order")).Put([]byte(orderKey(t)), []byte(t.ID))
}
func (r *Repository) DueTasks(ctx context.Context, now time.Time, limit int) (out []Task, err error) {
	return r.dueTasks(ctx, now, limit, nil)
}

// RetainedDueTasks requires a current original Store observation before
// reclaiming each pre-dispatch phase. A request needs its own durable first-
// send or receipt observation witness in this original repository.
func (r *Repository) RetainedDueTasks(ctx context.Context, now time.Time, limit int, stores map[model.MountID]RetainedWork) ([]Task, error) {
	if r.protection == nil || r.protection.chargeFence == nil || r.budgetAdmission == nil {
		return nil, ErrRepositoryProtectionRequired
	}
	return r.dueTasks(ctx, now, limit, func(tx *bolt.Tx, task Task) (bool, error) {
		work, ok := stores[task.Target.MountID]
		if !ok || task.OriginalFailure == nil || task.OriginalFailure.Target != task.Target {
			return false, nil
		}
		if task.Apply != nil || task.Recovery != nil {
			row, present, err := r.retainedDispatchTx(tx, task)
			if err != nil || !present || row.Retired || row.Store != work.Store {
				return false, err
			}
			if row.Issued {
				return task.State == "verifying" || task.State == "verifying_recovery" || task.State == "learning", nil
			}
			if task.State != "executing" && task.State != "executing_recovery" {
				return false, nil
			}
		} else if task.Receipt != nil || task.Completed != nil || task.CompletedRecovery != nil {
			return false, nil
		} else if len(task.Previous) > 0 && len(task.RecoveryHistory) == 0 {
			allowed, err := r.hasRetiredApplyProofTx(tx, task, work.Store)
			if err != nil || !allowed {
				return false, err
			}
		}
		if !work.Active {
			return false, nil
		}
		switch task.State {
		case "queued", "waiting_worker", "diagnosing", "planning", "recovering", "validating", "executing", "executing_recovery":
			if len(task.RecoveryHistory) > 0 {
				next, err := r.retainedRecoveryNextTx(tx, task, work.Store)
				return next != nil, err
			}
			fresh, ok := r.originalIntakeObservationTx(tx, task, work.Store.Scope)
			return ok && fresh.Target == task.Target && !now.Before(fresh.NotBefore) && !now.Before(RetryAfterDeadline(fresh.Failure)), nil
		}
		return false, nil
	})
}

func (r *Repository) dueTasks(ctx context.Context, now time.Time, limit int, eligible func(*bolt.Tx, Task) (bool, error)) (out []Task, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		cursor := tx.Bucket([]byte("due_tasks")).Cursor()
		ceiling := fmt.Sprintf("%020d:", now.UnixNano())
		var evaluations []Task
		for k, id := cursor.First(); k != nil && len(out) < limit; k, id = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(k) < 21 {
				return ErrTaskChanged
			}
			if string(k[:21]) > ceiling {
				break
			}
			var t Task
			if er := aiGet(tx, "tasks", string(id), &t); er != nil {
				return er
			}
			if terminal(t.State) {
				continue
			}
			if eligible != nil {
				ok, err := eligible(tx, t)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
			}
			if r.protection != nil && !r.connectionProbeOwnedTx(tx, t) {
				if !r.protection.boundTarget(t.Target) {
					continue
				}
				admitted, err := r.nativeTaskAdmittedTx(tx, t)
				if err != nil {
					return err
				}
				if !admitted {
					continue
				}
			}
			if evaluationTask(t) && !passiveReceipt(t) {
				if len(evaluations) < limit {
					evaluations = append(evaluations, t)
				}
				continue
			}
			out = append(out, t)
		}
		out = append(out, evaluations[:min(len(evaluations), max(0, limit-len(out)))]...)
		return nil
	})
	if err == nil {
		err = r.attachTargetBindings(ctx, out)
	}
	if err == nil && r.protection != nil {
		for _, task := range out {
			if task.Failure == "probe" {
				if _, _, err = r.connectionProbeInfo(ctx, task); err != nil {
					break
				}
			}
		}
	}
	return
}
func (r *Repository) RecentTasks(ctx context.Context, limit int) (out []Task, err error) {
	out = []Task{}
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.view(ctx, func(tx *bolt.Tx) error {
		out, err = readRecentTasks(tx, limit)
		return err
	})
	if err == nil {
		err = r.attachTargetBindings(ctx, out)
	}
	return
}

func readRecentTasks(tx *bolt.Tx, limit int) ([]Task, error) {
	out := []Task{}
	cursor := tx.Bucket([]byte("task_order")).Cursor()
	for k, id := cursor.Last(); k != nil && len(out) < limit; k, id = cursor.Prev() {
		var task Task
		if err := aiGet(tx, "tasks", string(id), &task); err != nil {
			return out, err
		}
		out = append(out, task)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}
