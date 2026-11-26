package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	bolt "go.etcd.io/bbolt"
)

var ErrTaskChanged = errors.New("AI task revision changed")
var ErrNotFound = errors.New("AI record not found")

type Task struct {
	Losses            []string                    `json:"losses,omitempty"`
	Replans           int                         `json:"replans,omitempty"`
	ProposalRetries   int                         `json:"proposal_retries,omitempty"`
	RecoveryHistory   []model.AICompletedRecovery `json:"recovery_history,omitempty"`
	Previous          []model.AIActionResult      `json:"previous,omitempty"`
	VerifyUntil       time.Time                   `json:"verify_until,omitempty"`
	Rules             []model.AIRuleRecord        `json:"rules,omitempty"`
	CompletedRecovery *model.AICompletedRecovery  `json:"completed_recovery,omitempty"`
	ID                string                      `json:"id"`
	Revision          uint64                      `json:"revision"`
	Target            model.AITarget              `json:"target"`
	Failure           string                      `json:"failure"`
	InputHash         string                      `json:"input_hash"`
	CycleID           string                      `json:"cycle_id"`
	State             string                      `json:"state"`
	LastError         string                      `json:"last_error"`
	Failures          int                         `json:"failures"`
	Completed         *model.AICompletedRepair    `json:"completed,omitempty"`
	Summary           string                      `json:"summary"`
	Capture           *model.AICapture            `json:"capture,omitempty"`
	Response          *model.AIResponse           `json:"response,omitempty"`
	Apply             *model.AIApplyRequest       `json:"apply,omitempty"`
	Receipt           *model.AIApplyReceipt       `json:"receipt,omitempty"`
	Recovery          *model.AIRecoveryRequest    `json:"recovery,omitempty"`
	CreatedAt         time.Time                   `json:"created_at"`
	UpdatedAt         time.Time                   `json:"updated_at"`
	NextAt            time.Time                   `json:"next_at"`
}
type Repository struct {
	db  *bolt.DB
	dir string
}

var aiBuckets = []string{"meta", "tasks", "task_keys", "budgets", "attempts", "registry", "rule_candidates", "notifications", "pins"}

func OpenRepository(dir string) (*Repository, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("absolute AI state directory required")
	}
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "ai.db")
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: 100 * time.Millisecond})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range aiBuckets {
			if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
				return err
			}
		}
		meta := tx.Bucket([]byte("meta"))
		version := meta.Get([]byte("schema_version"))
		if len(version) > 0 && string(version) != "1" {
			return errors.New("unsupported AI repository schema")
		}
		return meta.Put([]byte("schema_version"), []byte("1"))
	})
	if err == nil {
		err = platform.SecurePrivate(path, false)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Repository{db: db, dir: dir}, nil
}
func (r *Repository) Close() error { return r.db.Close() }
func (r *Repository) Cancel(ctx context.Context, id string) (t Task, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.db.Update(func(tx *bolt.Tx) error {
		if er := aiGet(tx, "tasks", id, &t); er != nil {
			return er
		}
		if terminal(t.State) {
			return nil
		}
		t.State = "canceled"
		t.Revision++
		t.UpdatedAt = time.Now().UTC()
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
	if limit < 1 || limit > 1000 {
		return task, ErrQueueFull
	}
	if err = ctx.Err(); err != nil {
		return
	}
	key := hashJSON([]any{target, failure, inputHash})
	err = r.db.Update(func(tx *bolt.Tx) error {
		index := tx.Bucket([]byte("task_keys"))
		if id := index.Get([]byte(key)); id != nil {
			return aiGet(tx, "tasks", string(id), &task)
		}
		pending := 0
		err := tx.Bucket([]byte("tasks")).ForEach(func(_, raw []byte) error {
			var t Task
			if err := json.Unmarshal(raw, &t); err != nil {
				return err
			}
			if !terminal(t.State) {
				pending++
			}
			return nil
		})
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
		return index.Put([]byte(key), []byte(task.ID))
	})
	return
}

var ErrQueueFull = errors.New("AI queue full")

func terminal(state string) bool {
	switch state {
	case "completed", "canceled", "stopped", "stale":
		return true
	}
	return false
}
func (r *Repository) Task(ctx context.Context, id string) (t Task, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	err = r.db.View(func(tx *bolt.Tx) error { return aiGet(tx, "tasks", id, &t) })
	return
}
func (r *Repository) Tasks(ctx context.Context) (tasks []Task, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	tasks = []Task{}
	err = r.db.View(func(tx *bolt.Tx) error {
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
	return
}
func (r *Repository) SaveTask(ctx context.Context, t Task) (Task, error) {
	if err := ctx.Err(); err != nil {
		return t, err
	}
	err := r.db.Update(func(tx *bolt.Tx) error {
		var old Task
		if err := aiGet(tx, "tasks", t.ID, &old); err != nil {
			return err
		}
		if old.Revision != t.Revision || old.Target != t.Target || terminal(old.State) {
			return ErrTaskChanged
		}
		t.Revision++
		t.UpdatedAt = time.Now().UTC()
		return aiPut(tx, "tasks", t.ID, t)
	})
	return t, err
}
func (r *Repository) PutArtifact(ctx context.Context, raw []byte) (string, error) {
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
