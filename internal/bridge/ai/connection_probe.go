package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const connectionProbeType = "connection_probe"

type connectionProbeRecord struct {
	SchemaVersion int               `json:"schema_version"`
	ConfigID      string            `json:"config_id"`
	Source        string            `json:"source"`
	ScopeHash     string            `json:"scope_hash"`
	TaskID        string            `json:"task_id"`
	CycleID       string            `json:"cycle_id"`
	Originals     []json.RawMessage `json:"originals"`
}

func connectionProbeKey(configID string) string {
	return hashJSON([]string{"connection_probe_owner_v1", configID})
}
func connectionProbeShape(t Task, configID string) bool {
	x := t.Target
	if t.Failure != "probe" || t.ID == "" || t.Revision == 0 || t.CycleID == "" || t.TargetBinding != "" || t.Capture != nil || t.Response != nil || t.Apply != nil || t.Recovery != nil || t.Receipt != nil || t.Completed != nil || t.CompletedRecovery != nil || len(t.Previous) > 0 || len(t.RecoveryHistory) > 0 || x.ProfileID != "" || x.EntryID != "" || x.JobID != "" || x.ConflictID != "" || x.NamespaceID != "" {
		return false
	}
	if x.Type == connectionProbeType {
		return x.RepositoryID == configID && x.MountID == "" && x.DiagnosticCycle == connectionProbeKey(configID)
	}
	// Legacy mount is historical evidence, never file/account/worker authority.
	return x.Type == "" && x.RepositoryID == "" && strings.HasPrefix(x.DiagnosticCycle, "probe:")
}
func (r *Repository) validateConnectionProbeRecord(p *connectionProbeRecord, original Task) ([]string, error) {
	if r.protection == nil {
		return nil, ErrRepositoryProtectionRequired
	}
	if p == nil || p.SchemaVersion != 1 || p.ConfigID != r.protection.scope.ConfigID || p.Source != r.protection.source || p.ScopeHash != hashJSON(r.protection.scope) || p.TaskID != original.ID || p.CycleID != original.CycleID || !connectionProbeShape(original, p.ConfigID) || len(p.Originals) == 0 {
		return nil, ErrEvidenceIntegrity
	}
	cycles, ids := map[string]bool{}, map[string]bool{}
	found := false
	for _, raw := range p.Originals {
		var t Task
		if json.Unmarshal(raw, &t) != nil || !connectionProbeShape(t, p.ConfigID) || ids[t.ID] {
			return nil, ErrEvidenceIntegrity
		}
		ids[t.ID], cycles[t.CycleID] = true, true
		if t.ID == p.TaskID {
			if t.Target != original.Target || t.CycleID != original.CycleID || t.InputHash != original.InputHash {
				return nil, ErrEvidenceIntegrity
			}
			found = true
		}
	}
	if !found {
		return nil, ErrEvidenceIntegrity
	}
	list := make([]string, 0, len(cycles))
	for cycle := range cycles {
		list = append(list, cycle)
	}
	sort.Strings(list)
	return list, nil
}
func (r *Repository) connectionProbeOwnedTx(tx *bolt.Tx, t Task) bool {
	return r.protection != nil && t.Failure == "probe" && string(tx.Bucket([]byte("task_keys")).Get([]byte(connectionProbeKey(r.protection.scope.ConfigID)))) == t.ID
}
func (r *Repository) connectionProbeInfo(ctx context.Context, t Task) (*connectionProbeRecord, []string, error) {
	if r.protection == nil {
		return nil, nil, ErrRepositoryProtectionRequired
	}
	err := r.view(ctx, func(tx *bolt.Tx) error {
		var current Task
		if !r.connectionProbeOwnedTx(tx, t) {
			return ErrEvidenceIntegrity
		}
		if err := aiGet(tx, "tasks", t.ID, &current); err != nil {
			return err
		}
		if hashJSON(current) != hashJSON(t) {
			return ErrTaskChanged
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return r.readConnectionProbeArchive(ctx, t)
}

func (r *Repository) readConnectionProbeArchive(ctx context.Context, t Task) (*connectionProbeRecord, []string, error) {
	seen := map[string]bool{}
	for id := t.EvidenceArchive; id != ""; {
		if seen[id] {
			return nil, nil, ErrEvidenceIntegrity
		}
		seen[id] = true
		raw, err := r.Artifact(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		var a taskEvidenceArchive
		var original Task
		if json.Unmarshal(raw, &a) != nil || a.SchemaVersion != 1 || a.TaskID != t.ID || json.Unmarshal(a.Task, &original) != nil || original.ID != t.ID || original.Target != t.Target || original.CycleID != t.CycleID || original.InputHash != t.InputHash || a.TaskRevision != original.Revision || original.Revision > t.Revision {
			return nil, nil, ErrEvidenceIntegrity
		}
		if a.ConnectionProbe != nil {
			cycles, err := r.validateConnectionProbeRecord(a.ConnectionProbe, original)
			return a.ConnectionProbe, cycles, err
		}
		id = original.EvidenceArchive
	}
	return nil, nil, ErrNotFound
}

// A failure label alone grants nothing: the source, immutable originals and
// original durable owner index must all agree before a model-only probe runs.
func (r *Repository) IsConnectionProbe(ctx context.Context, t Task) (bool, error) {
	if t.Failure != "probe" && t.Target.Type != connectionProbeType {
		return false, nil
	}
	if r.protection == nil {
		return false, nil
	}
	_, _, err := r.connectionProbeInfo(ctx, t)
	return err == nil, err
}
func (r *Repository) SupportsConnectionProbes() bool { return r.protection != nil }

func (r *Repository) SupportsRetainedConnectionProbes() bool {
	return r.protection != nil && r.protection.chargeFence != nil && r.budgetAdmission != nil
}

func (r *Repository) indexedConnectionProbe(ctx context.Context, configID string) (t Task, err error) {
	err = r.view(ctx, func(tx *bolt.Tx) error {
		id := tx.Bucket([]byte("task_keys")).Get([]byte(connectionProbeKey(configID)))
		if id == nil {
			return nil
		}
		if err := aiGet(tx, "tasks", string(id), &t); err != nil {
			return errors.Join(ErrEvidenceIntegrity, err)
		}
		return nil
	})
	return
}

// ConnectionProbeOwner reads the task and its immutable ownership evidence.
func (r *Repository) ConnectionProbeOwner(ctx context.Context, configID string) (*Task, error) {
	if r.protection == nil {
		return nil, ErrRepositoryProtectionRequired
	}
	if configID != r.protection.scope.ConfigID {
		return nil, model.ErrIdentityChanged
	}
	t, err := r.indexedConnectionProbe(ctx, configID)
	if err != nil || t.ID == "" {
		return nil, err
	}
	if _, _, err := r.connectionProbeInfo(ctx, t); err != nil {
		if errors.Is(err, ErrTaskChanged) {
			return nil, model.ErrVersionChanged
		}
		return nil, errors.Join(ErrEvidenceIntegrity, err)
	}
	return &t, nil
}

type connectionProbeCandidate struct {
	task      Task
	raw       []byte
	originals []json.RawMessage
	indexed   bool
}

// The old probe control route used the same decimal settings revision in its
// diagnostic cycle and input. Other records may share the historical failure
// label, with charges that belong to the installation rather than this owner.
func legacyConnectionProbeCandidate(t Task) bool {
	revision, found := strings.CutPrefix(t.Target.DiagnosticCycle, "probe:")
	value, err := strconv.ParseUint(revision, 10, 64)
	return t.Target.Type == "" && t.Failure == "probe" && found && err == nil && revision == strconv.FormatUint(value, 10) && t.InputHash == revision
}

func (r *Repository) readConnectionProbeCandidate(ctx context.Context, configID string) (out connectionProbeCandidate, err error) {
	err = r.view(ctx, func(tx *bolt.Tx) error {
		tasks := tx.Bucket([]byte("tasks"))
		if id := tx.Bucket([]byte("task_keys")).Get([]byte(connectionProbeKey(configID))); id != nil {
			out.indexed = true
			out.raw = append([]byte(nil), tasks.Get(id)...)
			return aiGet(tx, "tasks", string(id), &out.task)
		}
		return tasks.ForEach(func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var t Task
			if json.Unmarshal(raw, &t) != nil {
				return ErrEvidenceIntegrity
			}
			if t.Target.Type != connectionProbeType && !legacyConnectionProbeCandidate(t) {
				return nil
			}
			if !connectionProbeShape(t, configID) {
				return ErrEvidenceIntegrity
			}
			out.originals = append(out.originals, append(json.RawMessage(nil), raw...))
			if out.task.ID == "" || t.CreatedAt.After(out.task.CreatedAt) || t.CreatedAt.Equal(out.task.CreatedAt) && t.ID > out.task.ID {
				out.task = t
				out.raw = append([]byte(nil), raw...)
			}
			return nil
		})
	})
	return
}

// ExistingConnectionProbe is a read-only lookup that also finds records which
// predate the owner index. Those records still require adoption in their
// original repository before they can run as configuration-owned probes.
func (r *Repository) ExistingConnectionProbe(ctx context.Context, configID string) (*Task, error) {
	if r.protection == nil {
		return nil, ErrRepositoryProtectionRequired
	}
	if configID != r.protection.scope.ConfigID {
		return nil, model.ErrIdentityChanged
	}
	candidate, err := r.readConnectionProbeCandidate(ctx, configID)
	if err != nil || candidate.task.ID == "" {
		return nil, err
	}
	if candidate.indexed {
		return r.ConnectionProbeOwner(ctx, configID)
	}
	if candidate.task.Target.Type != "" {
		return nil, ErrEvidenceIntegrity
	}
	return &candidate.task, nil
}

// RetainedConnectionProbe returns the original configuration-owned probe for a
// coordinated historical repository. It never enqueues a replacement task.
func (r *Repository) RetainedConnectionProbe(ctx context.Context, configID string, now time.Time) (*Task, error) {
	if !r.SupportsRetainedConnectionProbes() {
		return nil, ErrRepositoryProtectionRequired
	}
	t, err := r.ConnectionProbeOwner(ctx, configID)
	if err != nil || t == nil || t.State != "queued" || t.CancellationRequested || t.NextAt.After(now) {
		return nil, err
	}
	return t, nil
}

func (r *Repository) WakeConnectionProbe(ctx context.Context, configID string, s config.AISettings, now time.Time) ([]string, error) {
	if r.protection == nil {
		return nil, ErrRepositoryProtectionRequired
	}
	if configID != r.protection.scope.ConfigID {
		return nil, model.ErrIdentityChanged
	}
	if s.Mode == "off" {
		return nil, nil
	}
	t, err := r.indexedConnectionProbe(ctx, configID)
	if err != nil {
		return nil, err
	}
	if t.State != "waiting_condition" || t.CancellationRequested || t.Wait == nil {
		return nil, nil
	}
	_, cycles, err := r.connectionProbeInfo(ctx, t)
	if err != nil {
		return nil, err
	}
	w := t.Wait
	if w.TaskID != t.ID || w.CycleID != t.CycleID || w.Target != t.Target || w.OwnerKey != t.OwnerKey || w.EpisodeID != t.EpisodeID {
		return nil, ErrEvidenceIntegrity
	}
	ready := false
	switch w.Reason {
	case WaitService:
		ready = w.Condition.Event == "model_retry_after" && !now.Before(w.Condition.NotBefore)
	case WaitAIConfiguration:
		_, endpointErr := config.NormalizeAIEndpoint(s.Endpoint)
		ready = w.Condition.Event == "model_configuration_changed" && w.Condition.Epoch != "" && w.Condition.Epoch != ModelConfigurationEpoch(s) && endpointErr == nil && strings.TrimSpace(s.Model) != "" && s.SecretRef != ""
	case WaitDailyBudget:
		ready = !now.Before(w.Condition.NotBefore) || t.BudgetStop != nil && int64(s.Budgets.DailyCalls) > t.BudgetStop.Limit
	case WaitCycleBudget:
		if t.BudgetStop != nil {
			switch t.BudgetStop.Dimension {
			case "cycle_calls":
				ready = int64(s.Budgets.CycleCalls) > t.BudgetStop.Limit
			case "learning_calls":
				ready = int64(s.Budgets.LearningCalls) > t.BudgetStop.Limit
			}
		}
	}
	if !ready {
		return nil, nil
	}
	woke := false
	err = r.updateWithBudgetAdmission(ctx, now, append([]string{t.CycleID}, cycles...), nil, func(tx *bolt.Tx, external CoordinatedBudgetUsage) error {
		var current Task
		if err := aiGet(tx, "tasks", t.ID, &current); err != nil {
			return err
		}
		if hashJSON(current) != hashJSON(t) || !r.connectionProbeOwnedTx(tx, current) {
			return ErrTaskChanged
		}
		if _, _, _, err := callBudgetTx(tx, t.CycleID, "diagnose", s.Budgets, now, external, cycles...); err != nil {
			if errors.Is(err, ErrBudget) {
				return nil
			}
			return err
		}
		pending, err := r.countActiveFailureTasks(tx, t.ID)
		if err != nil {
			return err
		}
		if s.Budgets.QueueSize < 1 || pending >= s.Budgets.QueueSize {
			return nil
		}
		old := current
		history := *current.Wait
		history.ResumedAt = now.UTC()
		current.WaitHistory = append(current.WaitHistory, history)
		current.Wait, current.State, current.ResumeState, current.NextAt = nil, "queued", "", time.Time{}
		current.Revision++
		current.UpdatedAt = now.UTC()
		if err := indexTaskTx(tx, current, &old); err != nil {
			return err
		}
		if err := aiPut(tx, "tasks", current.ID, current); err != nil {
			return err
		}
		woke = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if woke {
		return []string{t.ID}, nil
	}
	return nil, nil
}

func (r *Repository) EnqueueConnectionProbe(ctx context.Context, configID string, s config.AISettings) (Task, error) {
	return r.enqueueConnectionProbe(ctx, configID, s, nil)
}

// AdoptConnectionProbe binds a known legacy or existing task in its original
// repository. There is no authority to allocate a probe if the row disappeared.
func (r *Repository) AdoptConnectionProbe(ctx context.Context, configID string, s config.AISettings, expected Task) (Task, error) {
	task, err := r.enqueueConnectionProbe(ctx, configID, s, &expected)
	if err != nil {
		return Task{}, err
	}
	if !SameConnectionProbeOwner(task, expected) {
		return Task{}, model.ErrVersionChanged
	}
	return task, nil
}

// SameConnectionProbeOwner compares identity fields that survive requeuing.
func SameConnectionProbeOwner(a, b Task) bool {
	return a.ID != "" && a.ID == b.ID && a.CycleID == b.CycleID && a.Target == b.Target && a.InputHash == b.InputHash
}

func (r *Repository) enqueueConnectionProbe(ctx context.Context, configID string, s config.AISettings, expected *Task) (Task, error) {
	if r.protection == nil {
		return Task{}, ErrRepositoryProtectionRequired
	}
	if configID != r.protection.scope.ConfigID || s.Mode == "off" {
		return Task{}, model.ErrIdentityChanged
	}
	if s.Budgets.QueueSize < 1 || s.Budgets.QueueSize > 1000 {
		return Task{}, ErrQueueFull
	}
	key := connectionProbeKey(configID)
	candidate, err := r.readConnectionProbeCandidate(ctx, configID)
	if err != nil {
		return Task{}, err
	}
	owner, rawOwner, originals := candidate.task, candidate.raw, candidate.originals
	if expected != nil && !SameConnectionProbeOwner(owner, *expected) {
		return Task{}, model.ErrVersionChanged
	}
	refresh := r.connectionProbeNeedsRefresh(ctx, owner, s)
	if candidate.indexed {
		info, _, err := r.connectionProbeInfo(ctx, owner)
		if err != nil {
			return Task{}, err
		}
		if !refresh {
			return owner, nil
		}
		return r.publishConnectionProbe(ctx, owner, rawOwner, info, nil, true, false, s.Budgets.QueueSize)
	}
	newTask := owner.ID == ""
	if !newTask && owner.EvidenceArchive != "" {
		info, _, proofErr := r.readConnectionProbeArchive(ctx, owner)
		if proofErr == nil {
			if refresh {
				return r.publishConnectionProbe(ctx, owner, rawOwner, info, nil, true, false, s.Budgets.QueueSize)
			}
			err = r.update(ctx, func(tx *bolt.Tx) error {
				b, index := tx.Bucket([]byte("tasks")), tx.Bucket([]byte("task_keys"))
				if !bytes.Equal(b.Get([]byte(owner.ID)), rawOwner) {
					return ErrTaskChanged
				}
				if id := index.Get([]byte(key)); id != nil && string(id) != owner.ID {
					return ErrEvidenceIntegrity
				}
				return index.Put([]byte(key), []byte(owner.ID))
			})
			if err != nil {
				return Task{}, err
			}
			return r.Task(ctx, owner.ID)
		}
		if !errors.Is(proofErr, ErrNotFound) {
			return Task{}, proofErr
		}
	}
	if newTask {
		now := time.Now().UTC()
		owner = Task{ID: uuid.NewString(), Revision: 1, Target: model.AITarget{Type: connectionProbeType, RepositoryID: configID, DiagnosticCycle: key}, Failure: "probe", InputHash: key, CycleID: hashJSON([]string{connectionProbeType, configID}), State: "queued", CreatedAt: now, UpdatedAt: now}
		rawOwner, err = json.Marshal(owner)
		if err != nil {
			return Task{}, err
		}
		originals = []json.RawMessage{append([]byte(nil), rawOwner...)}
	}
	info := &connectionProbeRecord{SchemaVersion: 1, ConfigID: configID, Source: r.protection.source, ScopeHash: hashJSON(r.protection.scope), TaskID: owner.ID, CycleID: owner.CycleID, Originals: originals}
	if _, err = r.validateConnectionProbeRecord(info, owner); err != nil {
		return Task{}, err
	}
	if !newTask {
		if _, err = r.Evidence(ctx, owner.ID); err != nil {
			return Task{}, err
		}
	}
	return r.publishConnectionProbe(ctx, owner, rawOwner, info, originals, refresh, newTask, s.Budgets.QueueSize)
}

func (r *Repository) connectionProbeNeedsRefresh(ctx context.Context, owner Task, s config.AISettings) bool {
	if owner.State != "completed" || owner.CancellationRequested {
		return false
	}
	var cached ProbeResult
	err := r.view(ctx, func(tx *bolt.Tx) error { return aiGet(tx, "meta", "probe", &cached) })
	endpoint, endpointErr := config.NormalizeAIEndpoint(s.Endpoint)
	return err != nil || endpointErr != nil || !cached.MatchesLevel(endpoint, s.Model, s.Revision, s.Revision, s.Mode != "diagnose")
}

func (r *Repository) publishConnectionProbe(ctx context.Context, t Task, raw []byte, info *connectionProbeRecord, originals []json.RawMessage, refresh, fresh bool, limit int) (Task, error) {
	archive, err := json.Marshal(taskEvidenceArchive{SchemaVersion: 1, TaskID: t.ID, TaskRevision: t.Revision, Task: append(json.RawMessage(nil), raw...), ConnectionProbe: info})
	if err != nil {
		return Task{}, err
	}
	id, err := r.PutArtifact(ctx, archive)
	if err != nil {
		return Task{}, err
	}
	fields := map[string]json.RawMessage{}
	if json.Unmarshal(raw, &fields) != nil {
		return Task{}, ErrEvidenceIntegrity
	}
	fields["evidence_archive"], _ = json.Marshal(id)
	fields["revision"], _ = json.Marshal(t.Revision + 1)
	next := t
	next.EvidenceArchive, next.Revision = id, t.Revision+1
	if refresh {
		next.State, next.NextAt = "queued", time.Time{}
		fields["state"], _ = json.Marshal(next.State)
		fields["next_at"], _ = json.Marshal(next.NextAt)
	}
	published, err := json.Marshal(fields)
	if err != nil {
		return Task{}, err
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		b, index := tx.Bucket([]byte("tasks")), tx.Bucket([]byte("task_keys"))
		key := connectionProbeKey(info.ConfigID)
		if current := index.Get([]byte(key)); current != nil && string(current) != t.ID {
			return ErrTaskChanged
		}
		current := b.Get([]byte(t.ID))
		if current != nil && !bytes.Equal(current, raw) {
			return ErrTaskChanged
		}
		if !fresh && current == nil {
			return ErrTaskChanged
		}
		for _, original := range originals {
			var originalTask Task
			if json.Unmarshal(original, &originalTask) != nil {
				return ErrEvidenceIntegrity
			}
			if stored := b.Get([]byte(originalTask.ID)); stored != nil {
				if !bytes.Equal(stored, original) {
					return ErrTaskChanged
				}
			} else if originalTask.ID != t.ID {
				return ErrTaskChanged
			}
		}
		pending, err := r.countActiveFailureTasks(tx, t.ID)
		if err != nil {
			return err
		}
		if activeAdmission(next) && pending >= limit {
			return ErrQueueFull
		}
		if err := b.Put([]byte(t.ID), published); err != nil {
			return err
		}
		if fresh && current == nil {
			if err := r.recordNativeTaskCreationTx(tx, next); err != nil {
				return err
			}
		}
		var old *Task
		if current != nil {
			old = &t
		}
		if err := indexTaskTx(tx, next, old); err != nil {
			return err
		}
		return index.Put([]byte(key), []byte(t.ID))
	})
	if err != nil {
		if errors.Is(err, ErrTaskChanged) {
			var existing Task
			readErr := r.view(ctx, func(tx *bolt.Tx) error {
				key := tx.Bucket([]byte("task_keys")).Get([]byte(connectionProbeKey(info.ConfigID)))
				if key == nil {
					return ErrNotFound
				}
				return aiGet(tx, "tasks", string(key), &existing)
			})
			if readErr == nil {
				if _, _, check := r.connectionProbeInfo(ctx, existing); check == nil {
					return existing, nil
				}
			}
		}
		return Task{}, err
	}
	return r.Task(ctx, t.ID)
}
func (r *Repository) reserveConnectionProbeCall(ctx context.Context, t Task, kind string, limits config.AIBudgets, now time.Time) (string, error) {
	_, cycles, err := r.connectionProbeInfo(ctx, t)
	if err != nil {
		return "", err
	}
	if kind != "diagnose" && kind != "merge" || t.CancellationRequested || terminal(t.State) || t.State == "waiting_condition" {
		return "", ErrTaskChanged
	}
	var id string
	err = r.updateWithBudgetAdmission(ctx, now, append([]string{t.CycleID}, cycles...), &id, func(tx *bolt.Tx, external CoordinatedBudgetUsage) error {
		var current Task
		if err := aiGet(tx, "tasks", t.ID, &current); err != nil {
			return err
		}
		if hashJSON(current) != hashJSON(t) || !r.connectionProbeOwnedTx(tx, current) {
			return ErrTaskChanged
		}
		day, c, active, err := callBudgetTx(tx, t.CycleID, kind, limits, now, external, cycles...)
		if err != nil {
			return err
		}
		id, err = reserveCallTx(tx, t.CycleID, kind, now, day, c, active)
		return err
	})
	return id, err
}
