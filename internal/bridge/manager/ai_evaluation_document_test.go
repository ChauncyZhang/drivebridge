package manager

import (
	"net/http"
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
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationAutomaticallyRunsAndScoresOriginalDocument(t *testing.T) {
	ctx := t.Context()
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	core, err := m.LoadConfig(ctx)
	require.NoError(t, err)
	core.Remotes[0].AccountRoot = true
	core.Remotes[0].FolderToken = accountToken(core.Profiles[0].ID)
	core.Mounts[0].Mountpoint = t.TempDir()
	require.NoError(t, config.Save(m.ConfigFile(), core))
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	manifestPath, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
	require.NoError(t, err)
	manifest, manifestHash, err := loadEvaluationManifest(manifestPath)
	require.NoError(t, err)
	source, account := strings.Repeat("a", 40), evaluationAccountSHA256(spec)
	opts := AIEvaluationResumeOptions{ManifestPath: manifestPath, SourceCommit: source,
		JournalPath: filepath.Join(filepath.Dir(m.ConfigFile()), "evaluation", "document.json")}
	run := AIEvaluationFilePreparation{Slot: ai.AutonomyRunSlot{CaseID: "format-mark-chinese", Layer: "model", Platform: "portable", Repetition: 1},
		ExecutionID: uuid.NewString()}
	values, err := evaluationMountedInputs(manifest, manifestPath, run.Slot.CaseID)
	require.NoError(t, err)
	dir, err := model.AIEvaluationDirectory(run.ExecutionID)
	require.NoError(t, err)
	mountedDir := filepath.Join(spec.Mount.Mountpoint, "个人目录", dir)
	require.NoError(t, os.MkdirAll(mountedDir, 0700))
	mountedFile := filepath.Join(mountedDir, model.AIEvaluationDocumentName+".md")
	require.NoError(t, os.WriteFile(mountedFile, []byte(*values.Base), 0600))

	documentRead := func(revision, markdown string, at time.Time) model.AIEvaluationDocumentRead {
		return model.AIEvaluationDocumentRead{Revision: revision, XMLSHA256: digestEvaluationBytes([]byte(revision)),
			AIEvaluationContentObservation: model.AIEvaluationContentObservation{ObservationID: uuid.NewString(),
				SHA256: digestEvaluationBytes([]byte(markdown)), StartedAt: at, CompletedAt: at}}
	}
	now := time.Now().UTC()
	base := AIEvaluationProvisionedBase{ObjectSHA256: strings.Repeat("c", 64), ParentSHA256: strings.Repeat("d", 64),
		Document: documentRead("12", *values.Base, now.Add(-time.Second))}
	baseline := model.AIEvaluationFileBaseline{EntryID: model.EntryID(uuid.NewString()), Generation: 8,
		SnapshotID: model.SnapshotID(uuid.NewString()), ObjectSHA256: base.ObjectSHA256, ParentSHA256: base.ParentSHA256,
		BaseSHA256: base.Document.SHA256}
	target := model.AITarget{Type: "file_entry", MountID: mount, ProfileID: spec.Profile.ID, EntryID: baseline.EntryID}
	frozen, _, err := evaluationFileCase(manifest, manifestPath, AIEvaluationPreparation{Slot: run.Slot, Target: target, BeforeSHA256: baseline.BaseSHA256})
	require.NoError(t, err)
	job := target
	job.JobID, job.DiagnosticCycle = model.JobID(uuid.NewString()), uuid.NewString()
	failure := model.AIFailure{SchemaVersion: 1, Domain: "file", Target: job, Evaluation: true, Seq: 1, Generation: 9,
		EpisodeID: uuid.NewString(), SourceBinding: strings.Repeat("1", 64), EvidenceHash: strings.Repeat("2", 64)}
	plan := model.AIEvaluationValidatedPlan{Autonomous: true, InputSHA256: strings.Repeat("3", 64),
		ResponseSHA256: strings.Repeat("4", 64), PolicySHA256: strings.Repeat("5", 64),
		BaseSHA256: base.Document.SHA256, RemoteSHA256: base.Document.SHA256, RemoteDocumentRevision: "12",
		LocalSHA256: digestEvaluationBytes([]byte(*values.Local))}
	task := ai.Task{ID: uuid.NewString(), Revision: 2, State: "completed", Target: job, CycleID: strings.Repeat("6", 64),
		OwnerKey: uuid.NewString(), EpisodeID: failure.EpisodeID, OriginalFailure: &failure}
	day := now.Truncate(24 * time.Hour)
	budget := ai.BudgetUsage{SchemaVersion: 1, DayUTC: day.Format(time.DateOnly), ResetAt: day.Add(24 * time.Hour), Limit: 2, Remaining: 2}
	paid := ai.EvaluationModelEvidence{SchemaVersion: 1, TaskID: task.ID, TaskRevision: task.Revision, CycleID: task.CycleID,
		Reservations: 1, Responses: 1, AttemptSHA256: strings.Repeat("7", 64), UsageKnown: true, InputTokens: 15, OutputTokens: 8,
		Proposals: []ai.EvaluationModelProposal{{RequestSHA256: strings.Repeat("8", 64), PromptSHA256: strings.Repeat("9", 64),
			SchemaSHA256: strings.Repeat("a", 64), InputSHA256: plan.InputSHA256, ResponseSHA256: plan.ResponseSHA256}}}
	var proof atomic.Pointer[model.AIEvaluationFileProof]
	writeEvaluationPreflightEndpoint(t, m, root, "", func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/evaluation-build":
			return source, true
		case "/budget-usage":
			return budget, true
		case "/evaluation-original":
			var in evaluationOriginalIPCRequest
			result, readback := task, proof.Load()
			if readback == nil || decodeInput(r, &in) != nil || in.Failure != failure {
				return nil, false
			}
			result.Receipt, result.Completed = &readback.Completed.Receipt, &readback.Completed
			return result, true
		case "/evaluation-model-evidence":
			var in evaluationOriginalIPCRequest
			return paid, decodeInput(r, &in) == nil && in.Failure == failure && in.SourceCommit == source
		}
		return nil, false
	})
	var provisions, discoveries, readbacks atomic.Int32
	var wrongRevision atomic.Bool
	writeEvaluationPreflightEndpoint(t, m, spec.Paths.Root, mount, func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/status":
			return model.MountStatus{SchemaVersion: 1, MountID: mount, Running: true, LocalSaved: true, CloudState: "synced"}, r.Method == http.MethodGet
		case "/ai/evaluation-provision":
			var in evaluationProvisionIPCRequest
			if decodeInput(r, &in) != nil || in != (evaluationProvisionIPCRequest{
				SourceCommit: source, AccountSHA256: account, ManifestSHA256: manifestHash, Run: run, Base: *values.Base, Kind: model.KindDocx}) {
				return nil, false
			}
			provisions.Add(1)
			return evaluationProvisionResult{State: "awaiting_fixture_base_mount", Proof: &base}, true
		case "/ai/evaluation-baseline":
			var in evaluationBaselineIPCRequest
			if decodeInput(r, &in) != nil || in.SourceCommit != source || in.AccountSHA256 != account ||
				in.Baseline.ExecutionID != run.ExecutionID || in.Baseline.BaseSHA256 != plan.BaseSHA256 || in.Baseline.RemoteSHA256 != plan.RemoteSHA256 {
				return nil, false
			}
			result, revision := baseline, "12"
			if wrongRevision.Load() {
				revision = "13"
			}
			result.Document = documentRead(revision, *values.Base, time.Now().UTC())
			return result, true
		case "/ai/evaluation-failure":
			var in evaluationFailureIPCRequest
			local, err := os.ReadFile(mountedFile)
			if err != nil || string(local) != *values.Local || decodeInput(r, &in) != nil || in.SourceCommit != source ||
				in.AccountSHA256 != account || in.Source != (model.AIEvaluationFailureRequest{ExecutionID: run.ExecutionID,
				Target: target, Generation: failure.Generation, LocalSHA256: plan.LocalSHA256}) {
				return nil, false
			}
			discoveries.Add(1)
			at := time.Now().UTC()
			after := documentRead("13", frozen.AllowedOutputs[0], at)
			receipt := model.AIApplyReceipt{RequestID: uuid.NewString(), JobID: model.JobID(uuid.NewString()), EntryID: target.EntryID,
				CandidateHash: after.SHA256, Origin: "ai", Generation: 10, AcceptedAt: at}
			proof.Store(&model.AIEvaluationFileProof{Document: &after, ObjectSHA256: base.ObjectSHA256, ParentSHA256: base.ParentSHA256,
				Completed: model.AICompletedRepair{Receipt: receipt, FinalSnapshot: model.SnapshotID(uuid.NewString()), OutputHash: after.SHA256, InputHash: plan.InputSHA256},
				RepairEvidence: &model.AIEvaluationRepairEvidence{RequestID: receipt.RequestID, JobID: receipt.JobID,
					CandidateSHA256: after.SHA256, Dispatches: 1, ProviderResponse: true, RecordedAt: at, PolicyRevision: 1, DecisionSHA256: strings.Repeat("b", 64),
					Plan: &plan, Bundle: model.AIBundleRef{ID: strings.Repeat("c", 64), CodecVersion: 1, ProjectionVersion: 1},
					DocumentOperations: &model.AIEvaluationDocumentOperations{JournalSHA256: strings.Repeat("d", 64), Acknowledged: 1}}})
			return failure, true
		case "/ai/evaluation-file":
			var in evaluationFileIPCRequest
			result := proof.Load()
			if result == nil || decodeInput(r, &in) != nil || in.SourceCommit != source || in.AccountSHA256 != account ||
				in.File != (model.AIEvaluationFileRequest{ExecutionID: run.ExecutionID, EntryID: target.EntryID, RequestID: result.Completed.Receipt.RequestID}) {
				return nil, false
			}
			readbacks.Add(1)
			return result, true
		}
		return nil, false
	})

	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{RunFile: &run})
	require.NoError(t, err)
	wrongRevision.Store(true)
	_, err = m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{})
	require.ErrorIs(t, err, ErrInstanceChanged)
	require.Zero(t, discoveries.Load())
	wrongRevision.Store(false)
	for _, want := range []string{"fixture_base_mounted", "awaiting_fixture_save", "run_verified", "run_verified"} {
		status, err := m.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{})
		require.NoError(t, err)
		require.Equal(t, want, status.State)
		if want == "run_verified" {
			require.Equal(t, 1, status.VerifiedRuns)
			require.False(t, status.Passed)
			require.Equal(t, &run, status.RunFile)
			require.Equal(t, "13", status.FileReadback.Document.Revision)
		}
	}
	require.EqualValues(t, 1, provisions.Load())
	require.EqualValues(t, 1, discoveries.Load())
	require.EqualValues(t, 1, readbacks.Load())
	audit, err := m.AuditAIEvaluation(ctx, opts, nil)
	require.NoError(t, err)
	require.Equal(t, 1, audit.VerifiedRuns)
	require.Equal(t, audit.Audit.RequiredRuns-1, len(audit.Audit.Missing))
	require.False(t, audit.Passed)
	journal, err := readAIEvaluationJournal(opts.JournalPath, aiEvaluationHeader{1, manifestHash, source, hashConfig(m.ConfigFile()), account})
	require.NoError(t, err)
	tampered := *journal.FileReadback.RepairEvidence.Plan
	tampered.RemoteDocumentRevision = "11"
	journal.FileReadback.RepairEvidence.Plan = &tampered
	_, err = evaluationFileRunEvidence(manifest, manifestPath, journal)
	require.ErrorIs(t, err, ErrInstanceChanged)
}
