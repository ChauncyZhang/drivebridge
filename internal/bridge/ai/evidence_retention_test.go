package ai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// These tests preserve original repository records. They do not certify their
// application/repair outcome; executor and cloud F3 tests own that contract.
func evidenceRetentionTask(t *testing.T, r *Repository) Task {
	t.Helper()
	task, err := r.Enqueue(context.Background(), model.AITarget{Type: "file_entry", MountID: model.MountID(uuid.NewString()), ProfileID: model.ProfileID(uuid.NewString()), EntryID: model.EntryID(uuid.NewString())}, "original_failure", "original_input")
	require.NoError(t, err)
	return task
}

func TestAITaskPersistsOriginalCaptureSnapshotReference(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer r.Close()
	task := evidenceRetentionTask(t, r)
	task.Capture = &model.AICapture{RemoteSnapshot: model.SnapshotID(uuid.NewString())}
	task, err = r.SaveTask(ctx, task)
	require.NoError(t, err)
	loaded, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task.Capture.RemoteSnapshot, loaded.Capture.RemoteSnapshot, "durable task must keep its exact immutable capture snapshot")
}

func TestAIRetentionKeepsOriginalHistoricalAndUncertainIntents(t *testing.T) {
	for _, field := range []string{"previous", "recovery_history", "completed", "completed_recovery", "uncertain_apply", "rule_resolution", "resolution", "capture", "response"} {
		t.Run(field, func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			require.NoError(t, err)
			defer r.Close()
			task := evidenceRetentionTask(t, r)
			task.State = "stopped"
			switch field {
			case "previous":
				id, err := r.PutArtifact(ctx, []byte(`{"action_id":"original","action_hash":"bound-original-intent"}`))
				require.NoError(t, err)
				task.Previous = []model.AIActionResult{{ActionID: "original", Outcome: "not_admitted", EvidenceRefs: []string{id}}}
			case "recovery_history":
				task.RecoveryHistory = []model.AICompletedRecovery{{ActionID: "original", VerificationHash: strings.Repeat("a", 64)}}
			case "completed":
				task.Completed = &model.AICompletedRepair{Receipt: model.AIApplyReceipt{RequestID: "original"}}
			case "completed_recovery":
				task.CompletedRecovery = &model.AICompletedRecovery{ActionID: "original"}
			case "uncertain_apply":
				task.Apply = &model.AIApplyRequest{RequestID: "unknown-original", ValidationID: "original-validation"}
			case "rule_resolution":
				task.RuleResolution = &model.AIRuleResolution{FinalSnapshot: "original-final-snapshot"}
			case "resolution":
				task.Resolution = &ResolutionProof{TaskID: task.ID, OwnerKey: "original-owner"}
			case "capture":
				task.Capture = &model.AICapture{Sources: []model.AISource{{Ref: "original", Body: []byte("original full input")}}}
			case "response":
				task.Response = &model.AIResponse{Patches: []model.AIPatch{{Replacement: "original proposed candidate"}}}
			}
			task, err = r.SaveTask(ctx, task)
			require.NoError(t, err)
			require.NoError(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)))
			current, err := r.Task(ctx, task.ID)
			require.NoError(t, err, "historical and uncertain evidence cannot disappear at diagnostic expiry")
			require.Equal(t, "stopped", current.State, "retention cannot requeue or invent completion")
			require.Equal(t, task.CycleID, current.CycleID)
			if task.Apply != nil {
				require.Equal(t, task.Apply, current.Apply, "unknown application must retain original observation identity")
			}
		})
	}
}

func TestAIRetentionKeepsBudgetCycleTargetProvenance(t *testing.T) {
	for _, reserved := range []string{"call", "plan", "entry_cycle"} {
		t.Run(reserved, func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			require.NoError(t, err)
			defer r.Close()
			task := evidenceRetentionTask(t, r)
			task.State = "stopped"
			task, err = r.SaveTask(ctx, task)
			require.NoError(t, err)
			switch reserved {
			case "call":
				_, err = r.ReserveCall(ctx, task.CycleID, "diagnose", config.DefaultAISettings().Budgets, time.Now())
			case "plan":
				err = r.ReservePlan(ctx, task.CycleID, "original-plan")
			case "entry_cycle":
				err = r.ReserveEntryCycle(ctx, string(task.Target.EntryID), task.CycleID, time.Now())
			}
			require.NoError(t, err)
			require.NoError(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)))
			current, err := r.Task(ctx, task.ID)
			require.NoError(t, err, "retained counters must keep their original cycle-to-target provenance")
			require.Equal(t, task.Target, current.Target)
			require.Equal(t, task.CycleID, current.CycleID)
		})
	}
}

func TestAIRetentionArchivesExactEvidenceBeforeCompaction(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer r.Close()
	task := evidenceRetentionTask(t, r)
	task.State = "completed"
	task.Receipt = &model.AIApplyReceipt{RequestID: "original-accepted"}
	task.Apply = &model.AIApplyRequest{RequestID: "original-accepted"}
	task.Capture = &model.AICapture{Sources: []model.AISource{{Ref: "original", Body: []byte("original full input")}}}
	task.Response = &model.AIResponse{Summary: "original decision", Patches: []model.AIPatch{{Replacement: "original proposed candidate"}}, Evidence: []model.AISourceRange{{SourceRef: "original", Start: 1, End: 4}}}
	task, err = r.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)))
	compact, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, compact.Capture)
	require.Empty(t, compact.Response.Patches)
	// Read the durable link through its JSON wire representation so this RED
	// exercises original pruning rather than failing to compile on a new field.
	raw, err := json.Marshal(compact)
	require.NoError(t, err)
	var wire struct {
		Archive string `json:"evidence_archive"`
	}
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.NotEmpty(t, wire.Archive, "the task was compacted without transferring its original evidence")
	artifact, err := r.Artifact(ctx, wire.Archive)
	require.NoError(t, err)
	var archive struct {
		SchemaVersion int    `json:"schema_version"`
		TaskID        string `json:"task_id"`
		Task          Task   `json:"task"`
	}
	require.NoError(t, json.Unmarshal(artifact, &archive))
	require.Equal(t, 1, archive.SchemaVersion)
	require.Equal(t, task.ID, archive.TaskID)
	require.Equal(t, task, archive.Task)
	require.Equal(t, "original full input", string(archive.Task.Capture.Sources[0].Body))
	require.Equal(t, "original proposed candidate", archive.Task.Response.Patches[0].Replacement)
	evidence, err := r.Evidence(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, compact, evidence.Current)
	require.Len(t, evidence.Archived, 1)
	require.Equal(t, task, evidence.Archived[0])
	require.Equal(t, []string{wire.Archive}, evidence.Artifacts)
}

func TestAIEvidenceRejectsArchiveNewerThanOriginalTask(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer r.Close()
	task := evidenceRetentionTask(t, r)
	future := task
	future.Revision += 100
	raw, err := json.Marshal(future)
	require.NoError(t, err)
	artifact, err := json.Marshal(taskEvidenceArchive{SchemaVersion: 1, TaskID: task.ID, TaskRevision: future.Revision, Task: raw})
	require.NoError(t, err)
	task.EvidenceArchive, err = r.PutArtifact(ctx, artifact)
	require.NoError(t, err)
	task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("original input cannot be stripped")}}}
	task.State = "completed"
	task, err = r.SaveTask(ctx, task)
	require.NoError(t, err)
	_, err = r.Evidence(ctx, task.ID)
	require.ErrorIs(t, err, ErrEvidenceIntegrity, "an impossible future parent is not original evidence")
	require.ErrorIs(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)), ErrEvidenceIntegrity)
	current, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task, current)
}

func TestAIEvidenceRejectsChangedOriginalTaskKey(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer r.Close()
	task := evidenceRetentionTask(t, r)
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
		foreign := task
		foreign.ID = uuid.NewString()
		return aiPut(tx, "tasks", task.ID, foreign)
	}))
	_, err = r.Evidence(ctx, task.ID)
	require.ErrorIs(t, err, ErrEvidenceIntegrity, "requested task identity must match the original keyed record")
}

func TestAIEvidenceRejectsBrokenTypedArchiveBindings(t *testing.T) {
	for _, fault := range []string{"schema", "task_header", "task_payload", "target", "revision_binding", "missing_parent"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			require.NoError(t, err)
			defer r.Close()
			task := evidenceRetentionTask(t, r)
			original := task
			record := taskEvidenceArchive{SchemaVersion: 1, TaskID: task.ID, TaskRevision: task.Revision}
			switch fault {
			case "schema":
				record.SchemaVersion = 99
			case "task_header":
				record.TaskID = uuid.NewString()
			case "task_payload":
				original.ID = uuid.NewString()
			case "target":
				original.Target.ProfileID = model.ProfileID(uuid.NewString())
			case "revision_binding":
				record.TaskRevision++
			case "missing_parent":
				original.EvidenceArchive = strings.Repeat("a", 64)
			}
			record.Task, err = json.Marshal(original)
			require.NoError(t, err)
			raw, err := json.Marshal(record)
			require.NoError(t, err)
			task.EvidenceArchive, err = r.PutArtifact(ctx, raw)
			require.NoError(t, err)
			task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("uncompacted original source")}}}
			task.State = "completed"
			task, err = r.SaveTask(ctx, task)
			require.NoError(t, err)
			_, err = r.Evidence(ctx, task.ID)
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
			require.ErrorIs(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)), ErrEvidenceIntegrity)
			current, err := r.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task, current)
		})
	}
}

func TestAIRetentionKeepsOpaqueMetadataAndVerifiesArchivedBytes(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer r.Close()
	task := evidenceRetentionTask(t, r)
	task.State = "completed"
	task.Receipt = &model.AIApplyReceipt{RequestID: "original-accepted"}
	task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("full original source")}}}
	task, err = r.SaveTask(ctx, task)
	require.NoError(t, err)
	opaque := json.RawMessage(`{"original_counter":9007199254740993,"original_binding":"preserve"}`)
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
		var fields map[string]json.RawMessage
		b := tx.Bucket([]byte("tasks"))
		if err := json.Unmarshal(b.Get([]byte(task.ID)), &fields); err != nil {
			return err
		}
		fields["opaque_original_metadata"] = opaque
		raw, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		return b.Put([]byte(task.ID), raw)
	}))
	require.NoError(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)))
	var compactFields map[string]json.RawMessage
	require.NoError(t, r.db.View(func(tx *bolt.Tx) error {
		return json.Unmarshal(tx.Bucket([]byte("tasks")).Get([]byte(task.ID)), &compactFields)
	}))
	require.Equal(t, string(opaque), string(compactFields["opaque_original_metadata"]))
	current, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	raw, err := r.Artifact(ctx, current.EvidenceArchive)
	require.NoError(t, err)
	var envelope taskEvidenceArchive
	require.NoError(t, json.Unmarshal(raw, &envelope))
	var archivedFields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(envelope.Task, &archivedFields))
	require.Equal(t, string(opaque), string(archivedFields["opaque_original_metadata"]))
	// Actual immutable bytes, rather than a success flag, decide readability.
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "artifacts", current.EvidenceArchive), []byte("corrupt archive"), 0600))
	_, err = r.Evidence(ctx, task.ID)
	require.ErrorIs(t, err, ErrEvidenceIntegrity)
}

func TestAIEvidenceChecksOriginalActionArtifacts(t *testing.T) {
	for _, fault := range []string{"missing_current_artifact", "corrupt_archived_artifact", "mismatched_verification_digest", "wrong_request_owner"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			require.NoError(t, err)
			defer r.Close()
			task := evidenceRetentionTask(t, r)
			request := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: task.Target},
				Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1}}
			request.ActionHash = request.Digest()
			require.NoError(t, (&Pipeline{Repository: r}).archiveRecovery(ctx, &task, request, "not_admitted"))
			artifact := task.Previous[0].EvidenceRefs[0]
			digest := strings.Repeat("f", 64)
			proof := model.AICompletedRecovery{ActionID: uuid.NewString(), Outcome: "completed", VerificationHash: digest}
			task.RecoveryHistory = []model.AICompletedRecovery{proof}
			task.Previous = append(task.Previous, model.AIActionResult{ActionID: proof.ActionID, Outcome: "completed", EvidenceRefs: []string{digest}})
			if fault == "corrupt_archived_artifact" {
				raw, err := json.Marshal(task)
				require.NoError(t, err)
				task.EvidenceArchive, err = r.archiveTaskEvidence(ctx, raw, task)
				require.NoError(t, err)
				task.Previous, task.RecoveryHistory = nil, nil
			}
			task, err = r.SaveTask(ctx, task)
			require.NoError(t, err)
			evidence, err := r.Evidence(ctx, task.ID)
			require.NoError(t, err, "a recorded verification digest is valid without an artifact file")
			require.Contains(t, evidence.Artifacts, artifact)
			require.NotContains(t, evidence.Artifacts, digest)
			path := filepath.Join(r.dir, "artifacts", artifact)
			switch fault {
			case "missing_current_artifact":
				require.NoError(t, os.Remove(path))
			case "corrupt_archived_artifact":
				require.NoError(t, os.WriteFile(path, []byte(`{"invalid":"different original bytes"}`), 0600))
			case "mismatched_verification_digest":
				task.Previous[1].EvidenceRefs = []string{artifact}
				task, err = r.SaveTask(ctx, task)
				require.NoError(t, err)
			case "wrong_request_owner":
				foreign := request
				foreign.ActionID = uuid.NewString()
				raw, err := json.Marshal(foreign)
				require.NoError(t, err)
				id, err := r.PutArtifact(ctx, raw)
				require.NoError(t, err)
				task.Previous[0].EvidenceRefs = []string{id}
				_, err = r.SaveTask(ctx, task)
				require.NoError(t, err)
			}
			_, err = r.Evidence(ctx, task.ID)
			require.ErrorIs(t, err, ErrEvidenceIntegrity)
		})
	}
}

type changeTaskDuringEvidenceRead struct {
	context.Context
	checks int
	change func()
}

func (c *changeTaskDuringEvidenceRead) Err() error {
	c.checks++
	if c.checks == 3 {
		// The first two checks are the task read. The archive read happens
		// outside that transaction, so a different writer can commit here.
		c.change()
	}
	return c.Context.Err()
}

func TestAIEvidenceRejectsOpaqueCurrentRowChangeWhileReadingArchive(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer r.Close()
	task := evidenceRetentionTask(t, r)
	task.State = "completed"
	task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("archived original")}}}
	task, err = r.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)))
	before, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.NotEmpty(t, before.EvidenceArchive)
	changed := false
	readCtx := &changeTaskDuringEvidenceRead{Context: ctx, change: func() {
		changed = true
		require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket([]byte("tasks"))
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(b.Get([]byte(task.ID)), &fields); err != nil {
				return err
			}
			fields["opaque_original_reference"] = json.RawMessage(`{"original_count":9007199254740995}`)
			raw, err := json.Marshal(fields)
			if err != nil {
				return err
			}
			return b.Put([]byte(task.ID), raw)
		}))
	}}
	_, err = r.Evidence(readCtx, task.ID)
	require.True(t, changed)
	require.ErrorIs(t, err, ErrTaskChanged)
	after, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, before, after, "only unknown original metadata changed")
	_, err = r.Evidence(ctx, task.ID)
	require.NoError(t, err, "a fresh read can verify the newly committed row")
}

func TestAIRetentionArchiveFailureLeavesOriginalTaskIntact(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	require.NoError(t, err)
	defer r.Close()
	task := evidenceRetentionTask(t, r)
	task.State = "completed"
	task.Receipt = &model.AIApplyReceipt{RequestID: "original-accepted"}
	task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("irreplaceable original input")}}}
	task, err = r.SaveTask(ctx, task)
	require.NoError(t, err)
	// Real filesystem failure, without mocking or replacing the repository I/O.
	require.NoError(t, os.WriteFile(filepath.Join(r.dir, "artifacts"), []byte("not a directory"), 0600))
	require.Error(t, r.Prune(ctx, time.Now().Add(8*24*time.Hour)))
	current, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task, current, "failed archive cannot strip any original task field")
}

func TestAIRetentionRevalidatesOriginalTaskAndIntakeAfterArchiving(t *testing.T) {
	for _, change := range []string{"task_changed", "new_intake_reference", "new_budget_reference"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			require.NoError(t, err)
			defer r.Close()
			task := evidenceRetentionTask(t, r)
			task.State = "completed"
			task.Receipt = &model.AIApplyReceipt{RequestID: "original-accepted"}
			task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("original source before concurrent change")}}}
			task, err = r.SaveTask(ctx, task)
			require.NoError(t, err)
			diagnostic := evidenceRetentionTask(t, r)
			diagnostic.State = "stopped"
			diagnostic, err = r.SaveTask(ctx, diagnostic)
			require.NoError(t, err)
			held, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unlock := func() { once.Do(func() { close(release) }) }
			writerDone := make(chan error, 1)
			go func() {
				writerDone <- r.db.Update(func(tx *bolt.Tx) error {
					close(held)
					<-release
					if change == "new_intake_reference" {
						return aiPut(tx, "failure_intake", "new-original-reference", FailureIntake{SchemaVersion: 1, TaskID: diagnostic.ID, Current: true})
					}
					if change == "new_budget_reference" {
						return aiPut(tx, "budgets", "cycle:"+diagnostic.CycleID, budgetCount{Plans: []string{"new-original-reservation"}})
					}
					var current Task
					if err := aiGet(tx, "tasks", task.ID, &current); err != nil {
						return err
					}
					current.Summary = "new original state arrived"
					current.Revision++
					return aiPut(tx, "tasks", task.ID, current)
				})
			}()
			<-held
			pruneDone := make(chan error, 1)
			go func() { pruneDone <- r.Prune(ctx, time.Now().Add(8*24*time.Hour)) }()
			// Clean up before reporting any assertion failure: neither original
			// writer ownership nor the repository Close may be left blocked.
			var archived bool
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) && !archived {
				files, _ := os.ReadDir(filepath.Join(r.dir, "artifacts"))
				for _, f := range files {
					archived = archived || len(f.Name()) == 64
				}
				if !archived {
					time.Sleep(5 * time.Millisecond)
				}
			}
			unlock()
			require.NoError(t, <-writerDone)
			require.NoError(t, <-pruneDone)
			require.True(t, archived, "archive I/O must precede final writer transaction acquisition")
			if change == "task_changed" {
				current, err := r.Task(ctx, task.ID)
				require.NoError(t, err)
				require.Equal(t, "new original state arrived", current.Summary)
				require.NotNil(t, current.Capture, "stale archive cannot authorize stripping a changed task")
			} else {
				current, err := r.Task(ctx, diagnostic.ID)
				require.NoError(t, err, "fresh intake ownership wins over the early deletion plan")
				require.Equal(t, diagnostic, current)
			}
		})
	}
}
