package manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationFileReadbackRequiresTheSameRuntimeAndFrozenOracle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	core.Remotes[0].AccountRoot = true
	core.Remotes[0].FolderToken = accountToken(core.Profiles[0].ID)
	require.NoError(t, config.Save(m.ConfigFile(), core))
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	manifestPath, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(manifestPath), "fixtures/merge-independent-owner-date.json"))
	require.NoError(t, err)
	var labels struct {
		Remote   string `json:"remote"`
		Expected string `json:"expected_output"`
	}
	require.NoError(t, json.Unmarshal(raw, &labels))
	target := model.AITarget{Type: "file_entry", MountID: mount, ProfileID: core.Profiles[0].ID,
		EntryID: model.EntryID(uuid.NewString()), JobID: model.JobID(uuid.NewString()), DiagnosticCycle: uuid.NewString()}
	prepare := AIEvaluationPreparation{Slot: ai.AutonomyRunSlot{CaseID: "merge-independent-owner-date", Layer: "model", Platform: "portable", Repetition: 1},
		ExecutionID: uuid.NewString(), Target: target, BeforeSHA256: digestEvaluationBytes([]byte(labels.Remote))}
	commit := strings.Repeat("a", 40)
	opts := AIEvaluationResumeOptions{ManifestPath: manifestPath, JournalPath: filepath.Join(filepath.Dir(m.ConfigFile()), "evaluation", "resume.json"), SourceCommit: commit}
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	receipt := model.AIApplyReceipt{RequestID: uuid.NewString(), EntryID: target.EntryID, JobID: model.JobID(uuid.NewString()),
		CandidateHash: digestEvaluationBytes([]byte(labels.Expected)), Origin: "ai", AcceptedAt: now.Add(-time.Second)}
	completed := model.AICompletedRepair{Receipt: receipt, FinalSnapshot: model.SnapshotID(strings.Repeat("b", 64)), OutputHash: receipt.CandidateHash}
	task := ai.Task{ID: uuid.NewString(), Revision: 3, State: "completed", Target: target, CycleID: uuid.NewString(), OwnerKey: uuid.NewString(),
		EpisodeID: uuid.NewString(), Receipt: &receipt, Completed: &completed}
	proof := model.AIEvaluationFileProof{Completed: completed, File: model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(),
		SHA256: completed.OutputHash, StartedAt: now, CompletedAt: now}, ObjectSHA256: strings.Repeat("c", 64), ParentSHA256: strings.Repeat("d", 64),
		RepairEvidence: &model.AIEvaluationRepairEvidence{RequestID: receipt.RequestID, JobID: receipt.JobID, CandidateSHA256: receipt.CandidateHash,
			Dispatches: 1, ProviderResponse: true, RecordedAt: now, PolicyRevision: 1, DecisionSHA256: strings.Repeat("a", 64)}}
	var wrongBuild atomic.Bool
	wrongBuild.Store(true)
	url, instance, pid := serveEvaluationTestEndpoint(t, m, "", func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/task":
			var in struct {
				ID string `json:"id"`
			}
			return task, decodeInput(r, &in) == nil && in.ID == task.ID
		case "/evaluation-build":
			if wrongBuild.Load() {
				return strings.Repeat("f", 40), true
			}
			return commit, true
		case "/budget-usage":
			return ai.BudgetUsage{SchemaVersion: 1, DayUTC: day.Format("2006-01-02"), ResetAt: day.Add(24 * time.Hour), Used: 1, Limit: 1}, true
		}
		return nil, false
	})
	require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(), InstanceID: instance, PID: pid, Address: url, KeyRef: "control.key"}))
	require.NoError(t, os.WriteFile(filepath.Join(root, "control.key"), []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(filepath.Join(root, "control.key"), false))
	var reads atomic.Int32
	workerURL, workerInstance, workerPID := serveEvaluationTestEndpoint(t, m, mount, func(r *http.Request) (any, bool) {
		var in evaluationFileIPCRequest
		if r.URL.Path != "/ai/evaluation-file" || decodeInput(r, &in) != nil || in.SourceCommit != commit ||
			in.AccountSHA256 != evaluationAccountSHA256(spec) ||
			in.File != (model.AIEvaluationFileRequest{ExecutionID: prepare.ExecutionID, EntryID: target.EntryID, RequestID: receipt.RequestID}) {
			return nil, false
		}
		reads.Add(1)
		return proof, true
	})
	require.NoError(t, m.writeEndpoint(mount, endpoint{SchemaVersion: 1, MountID: mount, ConfigFile: m.ConfigFile(), InstanceID: workerInstance, PID: workerPID, Address: workerURL, KeyRef: "ipc.key"}))
	require.NoError(t, os.WriteFile(filepath.Join(spec.Paths.Root, "ipc.key"), []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(filepath.Join(spec.Paths.Root, "ipc.key"), false))

	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{Prepare: &prepare})
	require.NoError(t, err)
	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{AttachTaskID: task.ID})
	require.NoError(t, err)
	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{VerifyFile: true})
	require.ErrorIs(t, err, ErrInstanceChanged)
	require.Zero(t, reads.Load())
	wrongBuild.Store(false)
	status, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{VerifyFile: true})
	require.NoError(t, err)
	require.Equal(t, "awaiting_run_evidence", status.State)
	require.EqualValues(t, 1, reads.Load())
	require.Equal(t, proof.File.SHA256, status.FileReadback.File.SHA256)
	reopened, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{VerifyFile: true})
	require.NoError(t, err)
	require.Equal(t, status.FileReadback, reopened.FileReadback)
	require.EqualValues(t, 1, reads.Load())
	require.Zero(t, reopened.VerifiedRuns)

	manifest, _, err := loadEvaluationManifest(manifestPath)
	require.NoError(t, err)
	frozen, err := evaluationFileCase(manifest, manifestPath, prepare)
	require.NoError(t, err)
	foreign := proof
	foreignRepair := *proof.RepairEvidence
	foreignRepair.JobID = model.JobID(uuid.NewString())
	foreign.RepairEvidence = &foreignRepair
	require.ErrorIs(t, validateAIEvaluationFileResult(frozen, task, foreign), ErrInstanceChanged)
	wrong := proof
	wrong.RepairEvidence = nil
	wrong.File.SHA256 = digestEvaluationBytes([]byte("wrong even when both ports agree"))
	wrong.Completed.OutputHash, wrong.Completed.Receipt.CandidateHash = wrong.File.SHA256, wrong.File.SHA256
	badTask := task
	badTask.Receipt = &wrong.Completed.Receipt
	badTask.Completed = &wrong.Completed
	require.ErrorIs(t, validateAIEvaluationFileResult(frozen, badTask, wrong), model.ErrUnknownResult)
	prepare.BeforeSHA256 = strings.Repeat("7", 64)
	_, err = evaluationFileCase(manifest, manifestPath, prepare)
	require.ErrorIs(t, err, ErrInstanceChanged)
}

func serveEvaluationTestEndpoint(t *testing.T, m *Manager, mount model.MountID, respond func(*http.Request) (any, bool)) (string, string, int) {
	key := strings.Repeat("e", 64)
	instance := uuid.NewString()
	pid := os.Getpid()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("X-DriveBridge-Instance") != instance {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		value, ok := respond(r)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payload, _ := json.Marshal(value)
		_ = json.NewEncoder(w).Encode(envelope{Ready: true, InstanceID: instance, PID: pid, MountID: mount, ConfigFile: m.ConfigFile(), Data: payload})
	}))
	t.Cleanup(server.Close)
	return server.URL, instance, pid
}
