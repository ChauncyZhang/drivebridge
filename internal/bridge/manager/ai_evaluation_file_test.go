package manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
		Base     string `json:"base"`
		Local    string `json:"local"`
		Remote   string `json:"remote"`
		Expected string `json:"expected_output"`
	}
	require.NoError(t, json.Unmarshal(raw, &labels))
	target := model.AITarget{Type: "file_entry", MountID: mount, ProfileID: core.Profiles[0].ID,
		EntryID: model.EntryID(uuid.NewString()), JobID: model.JobID(uuid.NewString()), DiagnosticCycle: uuid.NewString(), ConflictID: model.ConflictID(uuid.NewString())}
	prepare := AIEvaluationPreparation{Slot: ai.AutonomyRunSlot{CaseID: "merge-independent-owner-date", Layer: "model", Platform: "portable", Repetition: 1},
		ExecutionID: uuid.NewString(), Target: target, BeforeSHA256: digestEvaluationBytes([]byte(labels.Remote))}
	commit := strings.Repeat("a", 40)
	opts := AIEvaluationResumeOptions{ManifestPath: manifestPath, JournalPath: filepath.Join(filepath.Dir(m.ConfigFile()), "evaluation", "resume.json"), SourceCommit: commit}
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	receipt := model.AIApplyReceipt{RequestID: uuid.NewString(), EntryID: target.EntryID, JobID: model.JobID(uuid.NewString()),
		CandidateHash: digestEvaluationBytes([]byte(labels.Expected)), Origin: "ai", Generation: 3, AcceptedAt: now.Add(-time.Second)}
	completed := model.AICompletedRepair{Receipt: receipt, FinalSnapshot: model.SnapshotID(strings.Repeat("b", 64)), OutputHash: receipt.CandidateHash, InputHash: strings.Repeat("7", 64)}
	task := ai.Task{ID: uuid.NewString(), Revision: 3, State: "completed", Target: target, CycleID: strings.Repeat("9", 64), OwnerKey: uuid.NewString(),
		EpisodeID: uuid.NewString(), Receipt: &receipt, Completed: &completed}
	failure := model.AIFailure{SchemaVersion: 1, Domain: "file", Seq: 7, Generation: 2, Evaluation: true, Target: target,
		EpisodeID: task.EpisodeID, SourceBinding: strings.Repeat("1", 64), EvidenceHash: strings.Repeat("2", 64)}
	task.OriginalFailure = &failure
	plan := model.AIEvaluationValidatedPlan{Autonomous: true, InputSHA256: completed.InputHash, ResponseSHA256: strings.Repeat("3", 64), PolicySHA256: strings.Repeat("4", 64),
		BaseSHA256: digestEvaluationBytes([]byte(labels.Base)), LocalSHA256: digestEvaluationBytes([]byte(labels.Local)), RemoteSHA256: prepare.BeforeSHA256}
	paid := ai.EvaluationModelEvidence{SchemaVersion: 1, TaskID: task.ID, TaskRevision: task.Revision, CycleID: task.CycleID,
		Reservations: 1, Responses: 1, AttemptSHA256: strings.Repeat("6", 64), UsageKnown: true, InputTokens: 10, OutputTokens: 8}
	proposal := ai.EvaluationModelProposal{RequestSHA256: strings.Repeat("5", 64), PromptSHA256: strings.Repeat("b", 64), SchemaSHA256: strings.Repeat("c", 64),
		InputSHA256: plan.InputSHA256, ResponseSHA256: plan.ResponseSHA256}
	var foreignModel atomic.Bool
	proof := model.AIEvaluationFileProof{Completed: completed, File: model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(),
		SHA256: completed.OutputHash, StartedAt: now, CompletedAt: now}, ObjectSHA256: strings.Repeat("c", 64), ParentSHA256: strings.Repeat("d", 64),
		RepairEvidence: &model.AIEvaluationRepairEvidence{RequestID: receipt.RequestID, JobID: receipt.JobID, CandidateSHA256: receipt.CandidateHash,
			Dispatches: 1, ProviderResponse: true, RecordedAt: now, PolicyRevision: 1, DecisionSHA256: strings.Repeat("a", 64),
			Bundle: model.AIBundleRef{ID: strings.Repeat("a", 64), CodecVersion: 1, ProjectionVersion: 1}, Plan: &plan}}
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
		case "/evaluation-model-evidence":
			var in evaluationOriginalIPCRequest
			value, response := paid, proposal
			if foreignModel.Load() {
				response.ResponseSHA256 = strings.Repeat("f", 64)
				value.UsageKnown, value.InputTokens, value.OutputTokens = false, 0, 0
			}
			value.Proposals = []ai.EvaluationModelProposal{response}
			return value, decodeInput(r, &in) == nil && in.Failure == failure && in.SourceCommit == commit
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
	frozen, kind, err := evaluationFileCase(manifest, manifestPath, prepare)
	require.NoError(t, err)
	foreign := proof
	foreignRepair := *proof.RepairEvidence
	foreignRepair.JobID = model.JobID(uuid.NewString())
	foreign.RepairEvidence = &foreignRepair
	require.ErrorIs(t, validateAIEvaluationFileResult(frozen, kind, task, foreign), ErrInstanceChanged)
	wrong := proof
	wrong.RepairEvidence = nil
	wrong.File.SHA256 = digestEvaluationBytes([]byte("wrong even when both ports agree"))
	wrong.Completed.OutputHash, wrong.Completed.Receipt.CandidateHash = wrong.File.SHA256, wrong.File.SHA256
	badTask := task
	badTask.Receipt = &wrong.Completed.Receipt
	badTask.Completed = &wrong.Completed
	require.ErrorIs(t, validateAIEvaluationFileResult(frozen, kind, badTask, wrong), model.ErrUnknownResult)
	_, manifestHash, err := loadEvaluationManifest(manifestPath)
	require.NoError(t, err)
	header := aiEvaluationHeader{1, manifestHash, commit, hashConfig(m.ConfigFile()), evaluationAccountSHA256(spec)}
	journal, err := readAIEvaluationJournal(opts.JournalPath, header)
	require.NoError(t, err)
	journal.Preparation.Generation, journal.Preparation.LocalSHA256 = failure.Generation, plan.LocalSHA256
	journal.Failure = &failure
	before := now.Add(-2 * time.Second)
	journal.Baseline = &model.AIEvaluationFileBaseline{EntryID: target.EntryID, Generation: 1, SnapshotID: model.SnapshotID(uuid.NewString()),
		BaseSHA256: plan.BaseSHA256, ObjectSHA256: proof.ObjectSHA256, ParentSHA256: proof.ParentSHA256, File: model.FileIdentity{
			Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(), SHA256: plan.RemoteSHA256, StartedAt: before, CompletedAt: before}}
	journal.Submission = &AIEvaluationSubmission{StartedAt: before, SavedAt: before}
	journal.FileReadback = nil
	require.NoError(t, atomicJSON(opts.JournalPath, journal))
	foreignModel.Store(true)
	incomplete, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{})
	require.NoError(t, err)
	require.Equal(t, "awaiting_run_evidence", incomplete.State)
	require.Zero(t, incomplete.VerifiedRuns, "a real call for a different answer cannot verify the repair")
	foreignModel.Store(false)
	verified, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{})
	require.NoError(t, err)
	require.Equal(t, "run_verified", verified.State)
	require.Equal(t, 1, verified.VerifiedRuns)
	require.False(t, verified.Passed, "the remaining frozen slots must stay in the denominator")
	restarted, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{VerifyFile: true})
	require.NoError(t, err)
	require.Equal(t, verified, restarted)
	sameRun := AIEvaluationFilePreparation{Slot: prepare.Slot, ExecutionID: prepare.ExecutionID}
	same, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{RunFile: &sameRun})
	require.NoError(t, err)
	require.Equal(t, verified, same, "terminal runs are reused through the automatic entrypoint")
	require.EqualValues(t, 2, reads.Load(), "resume automatically reads once and reuses the terminal outcome")
	journal, err = readAIEvaluationJournal(opts.JournalPath, header)
	require.NoError(t, err)
	require.NotNil(t, journal.RunEvidence)
	report, err := m.AuditAIEvaluation(ctx, opts, nil)
	require.NoError(t, err)
	require.Equal(t, 1, report.VerifiedRuns)
	require.False(t, report.Passed)
	require.Len(t, report.Audit.Missing, len(ai.RequiredAutonomyRuns(manifest))-1)
	doneDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, atomicJSON(filepath.Join(doneDir, "already-verified.json"), journal))
	batch := opts
	batch.JournalPath = doneDir
	next, err := m.AdvanceAIEvaluationFileBatch(ctx, batch)
	require.NoError(t, err)
	require.NotEqual(t, prepare.Slot, *next.Selected, "a certified original must never restart")
	require.Equal(t, "waiting_daily_budget", next.State)
	require.Equal(t, 1, next.VerifiedRuns)
	require.Equal(t, 1, next.PendingJournals)
	_, err = m.AuditAIEvaluation(ctx, opts, []string{opts.JournalPath})
	require.Error(t, err)
	t.Run("aggregate imports another native installation of the same account", func(t *testing.T) {
		var second aiEvaluationJournal
		copy, err := json.Marshal(journal)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(copy, &second))
		prepared, receipt := second.Preparation, &second.FileReadback.Completed.Receipt
		second.Origin.Platform, second.Origin.Arch = "windows", "amd64"
		second.Origin.MountID = model.MountID(uuid.NewString())
		second.Origin.ProfileID = model.ProfileID(uuid.NewString())
		second.Origin.RemoteID = model.RemoteID(uuid.NewString())
		second.Header.ConfigID = strings.Repeat("c", 64)
		second.Header.AccountSHA256 = evaluationDigest([]string{string(second.Origin.MountID), string(second.Origin.RemoteID),
			string(second.Origin.ProfileID), second.Origin.IdentitySHA256})
		prepared.ExecutionID, prepared.Slot.Layer, prepared.Slot.Platform = uuid.NewString(), "native", "windows"
		prepared.Target.MountID, prepared.Target.ProfileID = second.Origin.MountID, second.Origin.ProfileID
		prepared.Target.EntryID = model.EntryID(uuid.NewString())
		second.Failure.Target = prepared.Target
		second.Baseline.EntryID = prepared.Target.EntryID
		receipt.EntryID = prepared.Target.EntryID
		volume := &model.AIEvaluationNativeMount{SourceCommit: commit, AccountSHA256: second.Header.AccountSHA256,
			MountID: second.Origin.MountID, InstanceID: uuid.NewString(), Platform: "windows", Arch: "amd64",
			VolumeSHA256: strings.Repeat("e", 64), MountedAt: before.Add(-time.Second)}
		second.Submission.NativeMount, second.FileReadback.NativeMount = volume, volume
		second.Observation.ReceiptSHA256, second.Observation.ReadbackProofSHA256 = evaluationDigest(receipt), evaluationDigest(second.FileReadback.Completed)
		otherPath := filepath.Join(filepath.Dir(opts.JournalPath), "windows.json")
		storeSecond := func() {
			t.Helper()
			var err error
			second.RunEvidence, err = evaluationFileRunEvidence(manifest, manifestPath, second)
			require.NoError(t, err)
			require.NotNil(t, second.RunEvidence)
			require.NoError(t, atomicJSON(otherPath, second))
		}
		storeSecond()
		_, err = m.AuditAIEvaluation(ctx, opts, []string{otherPath})
		require.ErrorIs(t, err, ErrInstanceChanged, "a new execution label cannot reuse the same original work")

		second.Original.TaskID, second.Original.CycleID = uuid.NewString(), strings.Repeat("0", 64)
		second.ModelEvidence.TaskID, second.ModelEvidence.CycleID = second.Original.TaskID, second.Original.CycleID
		receipt.RequestID, receipt.JobID = uuid.NewString(), model.JobID(uuid.NewString())
		second.FileReadback.RepairEvidence.RequestID, second.FileReadback.RepairEvidence.JobID = receipt.RequestID, receipt.JobID
		second.Observation.ReceiptSHA256, second.Observation.ReadbackProofSHA256 = evaluationDigest(receipt), evaluationDigest(second.FileReadback.Completed)
		second.FileReadback.File.ObservationID = uuid.NewString()
		second.Baseline.ObjectSHA256, second.Baseline.ParentSHA256 = strings.Repeat("8", 64), strings.Repeat("9", 64)
		second.FileReadback.ObjectSHA256, second.FileReadback.ParentSHA256 = second.Baseline.ObjectSHA256, second.Baseline.ParentSHA256
		storeSecond()
		pending := aiEvaluationJournal{Header: journal.Header, Origin: journal.Origin}
		pendingPath := filepath.Join(filepath.Dir(opts.JournalPath), "pending.json")
		require.NoError(t, atomicJSON(pendingPath, pending))
		summary, err := m.AuditAIEvaluation(ctx, opts, []string{otherPath, pendingPath})
		require.NoError(t, err)
		require.Equal(t, 2, summary.VerifiedRuns)
		require.Equal(t, 1, summary.PendingJournals)
		require.Len(t, summary.Audit.Missing, len(ai.RequiredAutonomyRuns(manifest))-2)
		require.False(t, summary.Passed)
		folderOptions := opts
		folderOptions.JournalPath = filepath.Dir(opts.JournalPath)
		folderSummary, err := m.AuditAIEvaluation(ctx, folderOptions, nil)
		require.NoError(t, err, "the full corpus should not require one command-line argument per journal")
		require.Equal(t, summary, folderSummary)

		second.Origin.IdentitySHA256 = strings.Repeat("f", 64)
		require.NoError(t, atomicJSON(otherPath, second))
		_, err = m.AuditAIEvaluation(ctx, opts, []string{otherPath})
		require.ErrorIs(t, err, ErrInstanceChanged)
	})
	t.Run("native scope follows the original save across restart", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
			t.Skip("native acceptance requires macOS or Windows")
		}
		nativeJournal := journal
		prepared, submitted, readback := *journal.Preparation, *journal.Submission, *journal.FileReadback
		prepared.Slot.Layer, prepared.Slot.Platform = "native", runtime.GOOS
		nativeJournal.Preparation, nativeJournal.Submission, nativeJournal.FileReadback = &prepared, &submitted, &readback
		missing, err := evaluationFileRunEvidence(manifest, manifestPath, nativeJournal)
		require.NoError(t, err)
		require.Nil(t, missing, "platform labels without mounted endpoints cannot earn native credit")
		initial := model.AIEvaluationNativeMount{SourceCommit: commit, AccountSHA256: header.AccountSHA256,
			MountID: mount, InstanceID: uuid.NewString(), Platform: runtime.GOOS, Arch: runtime.GOARCH,
			VolumeSHA256: strings.Repeat("1", 64), MountedAt: before.Add(-time.Minute)}
		after := initial
		after.InstanceID, after.VolumeSHA256, after.MountedAt = uuid.NewString(), strings.Repeat("2", 64), before.Add(time.Second)
		submitted.NativeMount, readback.NativeMount = &initial, &after
		verified, err := evaluationFileRunEvidence(manifest, manifestPath, nativeJournal)
		require.NoError(t, err)
		require.NotNil(t, verified)
		require.True(t, evaluationHash(verified.RuntimeSHA256, 32))
		after.InstanceID = initial.InstanceID
		_, err = evaluationFileRunEvidence(manifest, manifestPath, nativeJournal)
		require.ErrorIs(t, err, ErrInstanceChanged, "an existing worker cannot switch volumes")
		after.InstanceID, after.MountedAt = uuid.NewString(), initial.MountedAt
		_, err = evaluationFileRunEvidence(manifest, manifestPath, nativeJournal)
		require.ErrorIs(t, err, ErrInstanceChanged, "a replacement worker must have mounted after the original save began")
	})
	mutations := 2
	journal.RunEvidence.NewMutations = &mutations
	require.NoError(t, atomicJSON(opts.JournalPath, journal))
	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{})
	require.ErrorIs(t, err, ErrInstanceChanged, "the cached score must still match the original evidence")

	prepare.BeforeSHA256 = strings.Repeat("7", 64)
	_, _, err = evaluationFileCase(manifest, manifestPath, prepare)
	require.ErrorIs(t, err, ErrInstanceChanged)
}

func TestAIEvaluationManualDocumentReadbackRejectsOrdinaryFileProof(t *testing.T) {
	ctx := t.Context()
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
	source := strings.Repeat("a", 40)
	opts := AIEvaluationResumeOptions{ManifestPath: manifestPath, SourceCommit: source,
		JournalPath: filepath.Join(filepath.Dir(m.ConfigFile()), "evaluation", "document.json")}
	target := model.AITarget{Type: "file_entry", ProfileID: spec.Profile.ID, MountID: mount,
		EntryID: model.EntryID(uuid.NewString()), DiagnosticCycle: uuid.NewString()}
	prep := AIEvaluationPreparation{Slot: ai.AutonomyRunSlot{CaseID: "format-mark-chinese", Layer: "model", Platform: "portable", Repetition: 1},
		ExecutionID: uuid.NewString(), BeforeSHA256: digestEvaluationBytes([]byte("Original name\n\nKeep footer\n")), Target: target}
	manifest, _, err := loadEvaluationManifest(manifestPath)
	require.NoError(t, err)
	frozen, kind, err := evaluationFileCase(manifest, manifestPath, prep)
	require.NoError(t, err)
	require.Equal(t, model.KindDocx, kind)
	require.NotEmpty(t, frozen.AllowedOutputs)
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	receipt := model.AIApplyReceipt{RequestID: uuid.NewString(), EntryID: target.EntryID, JobID: model.JobID(uuid.NewString()),
		CandidateHash: digestEvaluationBytes([]byte(frozen.AllowedOutputs[0])), Origin: "ai", Generation: 3, AcceptedAt: now.Add(-time.Second)}
	completed := model.AICompletedRepair{Receipt: receipt, FinalSnapshot: model.SnapshotID(uuid.NewString()), OutputHash: receipt.CandidateHash}
	task := ai.Task{ID: uuid.NewString(), Revision: 3, State: "completed", Target: target, CycleID: strings.Repeat("9", 64),
		OwnerKey: uuid.NewString(), EpisodeID: uuid.NewString(), Receipt: &receipt, Completed: &completed}
	document := model.AIEvaluationDocumentRead{Revision: "12", XMLSHA256: strings.Repeat("e", 64),
		AIEvaluationContentObservation: model.AIEvaluationContentObservation{ObservationID: uuid.NewString(), SHA256: completed.OutputHash,
			StartedAt: now, CompletedAt: now}}
	writeEvaluationPreflightEndpoint(t, m, root, "", func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/task":
			var in struct{ ID string }
			return task, decodeInput(r, &in) == nil && in.ID == task.ID
		case "/evaluation-build":
			return source, true
		case "/budget-usage":
			return ai.BudgetUsage{SchemaVersion: 1, DayUTC: day.Format(time.DateOnly), ResetAt: day.Add(24 * time.Hour), Used: 1, Limit: 1}, true
		}
		return nil, false
	})
	var docProof atomic.Bool
	writeEvaluationPreflightEndpoint(t, m, spec.Paths.Root, mount, func(r *http.Request) (any, bool) {
		var in evaluationFileIPCRequest
		if r.Method != http.MethodPost || r.URL.Path != "/ai/evaluation-file" || decodeInput(r, &in) != nil ||
			in.SourceCommit != source || in.AccountSHA256 != evaluationAccountSHA256(spec) ||
			in.File != (model.AIEvaluationFileRequest{ExecutionID: prep.ExecutionID, EntryID: target.EntryID, RequestID: receipt.RequestID}) {
			return nil, false
		}
		proof := model.AIEvaluationFileProof{Completed: completed, ObjectSHA256: strings.Repeat("c", 64), ParentSHA256: strings.Repeat("d", 64)}
		if docProof.Load() {
			proof.Document = &document
		} else {
			proof.File = model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: document.ObservationID,
				SHA256: document.SHA256, StartedAt: now, CompletedAt: now}
		}
		return proof, true
	})
	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{Prepare: &prep})
	require.NoError(t, err)
	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{AttachTaskID: task.ID})
	require.NoError(t, err)
	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{VerifyFile: true})
	require.ErrorIs(t, err, ErrInstanceChanged)
	docProof.Store(true)
	status, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{VerifyFile: true})
	require.NoError(t, err)
	require.Equal(t, "awaiting_run_evidence", status.State)
	require.Equal(t, &document, status.FileReadback.Document)
	require.Zero(t, status.VerifiedRuns, "readback alone cannot earn a score without original model and dispatch evidence")
	reopened, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{})
	require.NoError(t, err)
	require.Equal(t, status.FileReadback, reopened.FileReadback)
	require.Zero(t, reopened.VerifiedRuns)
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
