package manager

import (
	"context"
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
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationPreparesOnlyAnIndependentlyVerifiedOrdinaryFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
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
	slot := ai.AutonomyRunSlot{CaseID: "merge-same-line-compatible", Layer: "model", Platform: "portable", Repetition: 1}
	values, err := evaluationMountedInputs(manifest, manifestPath, slot.CaseID)
	require.NoError(t, err)
	commit := strings.Repeat("a", 40)
	opts := AIEvaluationResumeOptions{ManifestPath: manifestPath, SourceCommit: commit, JournalPath: filepath.Join(filepath.Dir(m.ConfigFile()), "evaluation", "resume.json")}
	request := AIEvaluationFilePreparation{Slot: slot, ExecutionID: uuid.NewString()}
	dir, err := model.AIEvaluationDirectory(request.ExecutionID)
	require.NoError(t, err)
	mountedDir := filepath.Join(spec.Mount.Mountpoint, "个人目录", dir)
	require.NoError(t, os.MkdirAll(mountedDir, 0700))
	mountedFixture := filepath.Join(mountedDir, model.AIEvaluationFileName)
	require.NoError(t, os.WriteFile(mountedFixture, []byte(*values.Base), 0600))
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	budget := ai.BudgetUsage{SchemaVersion: 1, DayUTC: day.Format("2006-01-02"), ResetAt: day.Add(24 * time.Hour), Used: 1, Limit: 2, Remaining: 1}
	baseline := model.AIEvaluationFileBaseline{EntryID: model.EntryID(uuid.NewString()), Generation: 8,
		SnapshotID: model.SnapshotID(uuid.NewString()), BaseSHA256: digestEvaluationBytes([]byte(*values.Base)),
		File: model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(),
			SHA256: digestEvaluationBytes([]byte(*values.Remote)), StartedAt: now, CompletedAt: now},
		ObjectSHA256: strings.Repeat("c", 64), ParentSHA256: strings.Repeat("d", 64)}
	providerBaseRead := now.Add(-time.Second)
	provisionedBase := AIEvaluationProvisionedBase{File: model.FileIdentity{Kind: model.FileIdentityObservation,
		ObservationID: uuid.NewString(), SHA256: baseline.BaseSHA256, StartedAt: providerBaseRead, CompletedAt: providerBaseRead},
		ObjectSHA256: baseline.ObjectSHA256, ParentSHA256: baseline.ParentSHA256}
	target := model.AITarget{Type: "file_entry", MountID: mount, ProfileID: spec.Profile.ID, EntryID: baseline.EntryID}
	conflicted := target
	conflicted.ConflictID = model.ConflictID(uuid.NewString())
	fact := model.AIFailure{SchemaVersion: 1, Seq: 1, Domain: "file", Generation: 9, Target: conflicted,
		EvidenceHash: strings.Repeat("a", 64), SourceBinding: strings.Repeat("b", 64), EpisodeID: uuid.NewString(), Evaluation: true}
	original := ai.Task{ID: uuid.NewString(), OwnerKey: strings.Repeat("c", 64), CycleID: strings.Repeat("d", 64),
		Revision: 1, Target: conflicted, EpisodeID: fact.EpisodeID, OriginalFailure: &fact, State: "queued"}
	var wrongBuild, wrongBytes, wrongObject, busy, lateBusy, exhausted, failureAvailable atomic.Bool
	wrongBuild.Store(true)
	wrongBytes.Store(true)
	url, instance, pid := serveEvaluationTestEndpoint(t, m, "", func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/evaluation-build":
			if wrongBuild.Load() {
				return strings.Repeat("f", 40), true
			}
			return commit, true
		case "/evaluation-original":
			var in evaluationOriginalIPCRequest
			return original, failureAvailable.Load() && decodeInput(r, &in) == nil && in.Failure == fact
		case "/budget-usage":
			if exhausted.Load() {
				spent := budget
				spent.Used, spent.Remaining = spent.Limit, 0
				return spent, true
			}
			return budget, true
		}
		return nil, false
	})
	require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(), InstanceID: instance, PID: pid, Address: url, KeyRef: "control.key"}))
	keyPath := filepath.Join(root, "control.key")
	require.NoError(t, os.WriteFile(keyPath, []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(keyPath, false))
	var provisions, mountReads, observations, discoveries atomic.Int32
	account := evaluationAccountSHA256(spec)
	submissionMarker := filepath.Join(root, "evaluation-submissions", account, request.ExecutionID+".json")
	localHash := digestEvaluationBytes([]byte(*values.Local))
	workerURL, workerInstance, workerPID := serveEvaluationTestEndpoint(t, m, mount, func(r *http.Request) (any, bool) {
		switch r.URL.Path {
		case "/ai/evaluation-provision":
			var in evaluationProvisionIPCRequest
			if decodeInput(r, &in) != nil || in != (evaluationProvisionIPCRequest{SourceCommit: commit, AccountSHA256: account,
				ManifestSHA256: manifestHash, Run: request, Base: *values.Base}) {
				return nil, false
			}
			provisions.Add(1)
			return evaluationProvisionResult{State: "awaiting_fixture_base_mount", Proof: &provisionedBase}, true
		case "/status":
			status := model.MountStatus{SchemaVersion: 1, MountID: mount, Running: true, LocalSaved: true, CloudState: "synced"}
			if busy.Load() {
				status.Queued = 1
			}
			if lateBusy.Load() {
				if _, err := os.Stat(submissionMarker); err == nil {
					status.Queued = 1
				}
			}
			return status, r.Method == http.MethodGet
		case "/ai/evaluation-remote":
			var in evaluationRemoteEditIPCRequest
			wantProvision := evaluationProvisionIPCRequest{SourceCommit: commit, AccountSHA256: account,
				ManifestSHA256: manifestHash, Run: request, Base: *values.Base}
			if decodeInput(r, &in) != nil || in.Provision != wantProvision || !in.CanDispatch || in.Remote != *values.Remote ||
				in.Mounted.EntryID != baseline.EntryID || in.Mounted.SnapshotID != baseline.SnapshotID ||
				!validAIEvaluationMountBaseline(provisionedBase, in.Mounted) {
				return nil, false
			}
			observations.Add(1)
			remote := baseline
			if wrongBytes.Load() {
				remote.File.SHA256 = digestEvaluationBytes([]byte("unrelated provider bytes"))
			}
			if wrongObject.Load() {
				remote.ObjectSHA256 = strings.Repeat("7", 64)
			}
			return evaluationRemoteEditResult{State: "fixture_remote_staged", Baseline: &remote}, true
		case "/ai/evaluation-baseline":
			var in evaluationBaselineIPCRequest
			if decodeInput(r, &in) != nil || in.SourceCommit != commit || in.AccountSHA256 != account ||
				in.Baseline.ExecutionID != request.ExecutionID || in.Baseline.BaseSHA256 != baseline.BaseSHA256 {
				return nil, false
			}
			if in.Baseline.RemoteSHA256 == baseline.BaseSHA256 {
				mountReads.Add(1)
				mounted := baseline
				mounted.File.SHA256, mounted.File.ObservationID = baseline.BaseSHA256, uuid.NewString()
				mounted.File.StartedAt, mounted.File.CompletedAt = now.Add(-time.Millisecond), now.Add(-time.Millisecond)
				return mounted, true
			}
			if in.Baseline.RemoteSHA256 != baseline.File.SHA256 {
				return nil, false
			}
			read := observations.Add(1)
			if read > 3 {
				fresh := baseline
				readAt := time.Now().UTC()
				fresh.File.ObservationID, fresh.File.StartedAt, fresh.File.CompletedAt = uuid.NewString(), readAt, readAt
				return fresh, true
			}
			return baseline, true
		case "/ai/evaluation-failure":
			var in evaluationFailureIPCRequest
			if decodeInput(r, &in) != nil || in.SourceCommit != commit || in.AccountSHA256 != account ||
				in.Source != (model.AIEvaluationFailureRequest{ExecutionID: request.ExecutionID, Target: target, Generation: 9, LocalSHA256: localHash, RequireConflict: true}) {
				return nil, false
			}
			discoveries.Add(1)
			if failureAvailable.Load() {
				return fact, true
			}
			return nil, true
		}
		return nil, false
	})
	require.NoError(t, m.writeEndpoint(mount, endpoint{SchemaVersion: 1, MountID: mount, ConfigFile: m.ConfigFile(), InstanceID: workerInstance, PID: workerPID, Address: workerURL, KeyRef: "ipc.key"}))
	keyPath = filepath.Join(spec.Paths.Root, "ipc.key")
	require.NoError(t, os.WriteFile(keyPath, []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(keyPath, false))

	call := AIEvaluationResumeRequest{PrepareFile: &request}
	_, err = m.ResumeAIEvaluation(ctx, opts, call)
	require.ErrorIs(t, err, ErrInstanceChanged)
	require.Zero(t, observations.Load())
	wrongBuild.Store(false)
	provision := AIEvaluationResumeRequest{ProvisionFile: &request}
	automatic := AIEvaluationResumeRequest{RunFile: &request}
	passive := AIEvaluationResumeRequest{}
	quotaStart := opts
	quotaStart.JournalPath = filepath.Join(filepath.Dir(opts.JournalPath), "quota-start.json")
	exhausted.Store(true)
	initialWait, err := m.ResumeAIEvaluation(ctx, quotaStart, automatic)
	require.NoError(t, err)
	require.Equal(t, "waiting_daily_budget", initialWait.State)
	require.Equal(t, &request, initialWait.RunFile)
	require.Nil(t, initialWait.Provision)
	wrongRun := request
	wrongRun.ExecutionID = uuid.NewString()
	_, err = m.ResumeAIEvaluation(ctx, quotaStart, AIEvaluationResumeRequest{RunFile: &wrongRun})
	require.ErrorIs(t, err, ErrPending)
	_, err = m.ResumeAIEvaluation(ctx, quotaStart, AIEvaluationResumeRequest{ProvisionFile: &wrongRun})
	require.ErrorIs(t, err, ErrPending)
	initialWait, err = m.ResumeAIEvaluation(ctx, quotaStart, passive)
	require.NoError(t, err)
	require.Equal(t, "waiting_daily_budget", initialWait.State)
	require.Equal(t, &request, initialWait.RunFile)
	require.Zero(t, provisions.Load())
	generatedOptions := quotaStart
	generatedOptions.JournalPath = filepath.Join(filepath.Dir(opts.JournalPath), "auto-id.json")
	selectedCase := AIEvaluationResumeRequest{RunFile: &AIEvaluationFilePreparation{Slot: slot}}
	generated, err := m.ResumeAIEvaluation(ctx, generatedOptions, selectedCase)
	require.NoError(t, err)
	require.Equal(t, "waiting_daily_budget", generated.State)
	require.True(t, validID(generated.RunFile.ExecutionID))
	require.NotEqual(t, request.ExecutionID, generated.RunFile.ExecutionID)
	repeated, err := m.ResumeAIEvaluation(ctx, generatedOptions, selectedCase)
	require.NoError(t, err)
	require.Equal(t, generated.RunFile, repeated.RunFile)
	require.Zero(t, provisions.Load())
	exhausted.Store(false)
	cloudBase, err := m.ResumeAIEvaluation(ctx, opts, automatic)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_base_mount", cloudBase.State)
	require.Equal(t, &provisionedBase, cloudBase.Provision.Base)
	require.Nil(t, cloudBase.Preparation)
	require.NoError(t, os.WriteFile(mountedFixture, []byte("stale bytes on the mount\n"), 0600))
	_, err = m.ResumeAIEvaluation(ctx, opts, provision)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Zero(t, mountReads.Load())
	require.NoError(t, os.WriteFile(mountedFixture, []byte(*values.Base), 0600))
	mounted, err := m.ResumeAIEvaluation(ctx, opts, passive)
	require.NoError(t, err)
	require.Equal(t, "fixture_base_mounted", mounted.State)
	require.EqualValues(t, 1, mountReads.Load())
	retained, err := m.ResumeAIEvaluation(ctx, opts, provision)
	require.NoError(t, err)
	require.Equal(t, mounted, retained)
	require.EqualValues(t, 1, mountReads.Load())
	require.EqualValues(t, 1, provisions.Load())
	_, err = m.ResumeAIEvaluation(ctx, opts, call)
	require.ErrorIs(t, err, ErrInstanceChanged)
	require.Zero(t, discoveries.Load())
	wrongBytes.Store(false)
	wrongObject.Store(true)
	_, err = m.ResumeAIEvaluation(ctx, opts, call)
	require.ErrorIs(t, err, ErrInstanceChanged)
	require.Zero(t, discoveries.Load())
	wrongObject.Store(false)
	status, err := m.ResumeAIEvaluation(ctx, opts, passive)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_save", status.State)
	require.Equal(t, &baseline, status.Baseline)
	require.Equal(t, target, status.Preparation.Target)
	require.Equal(t, baseline.Generation+1, status.Preparation.Generation)
	require.Equal(t, localHash, status.Preparation.LocalSHA256)
	require.Equal(t, baseline.File.SHA256, status.Preparation.BeforeSHA256)
	require.Equal(t, &budget, status.Budget)
	require.Nil(t, status.Original)
	require.Zero(t, status.VerifiedRuns)

	reopened, err := newManager(m.options, dependencies{domain: m.domain})
	require.NoError(t, err)
	defer reopened.Close()
	after, err := reopened.ResumeAIEvaluation(ctx, opts, call)
	require.NoError(t, err)
	require.Equal(t, status, after)
	require.EqualValues(t, 3, observations.Load(), "restart must retain the original verified baseline")
	require.EqualValues(t, 1, discoveries.Load())
	other := request
	other.ExecutionID = uuid.NewString()
	_, err = reopened.ResumeAIEvaluation(ctx, opts, AIEvaluationResumeRequest{PrepareFile: &other})
	require.ErrorIs(t, err, ErrPending)

	submit := AIEvaluationResumeRequest{SubmitFile: true}
	busy.Store(true)
	queued, err := reopened.ResumeAIEvaluation(ctx, opts, passive)
	require.NoError(t, err)
	require.Equal(t, "waiting_upload_queue", queued.State)
	body, err := os.ReadFile(mountedFixture)
	require.NoError(t, err)
	require.Equal(t, *values.Base, string(body))
	require.Nil(t, queued.Submission)
	busy.Store(false)
	lateBusy.Store(true)
	queued, err = reopened.ResumeAIEvaluation(ctx, opts, passive)
	require.NoError(t, err)
	require.Equal(t, "waiting_upload_queue", queued.State)
	require.Nil(t, queued.Submission)
	body, err = os.ReadFile(mountedFixture)
	require.NoError(t, err)
	require.Equal(t, *values.Base, string(body))
	deferred, err := readEvaluationSubmissionMarker(submissionMarker)
	require.NoError(t, err)
	require.NotNil(t, deferred)
	require.True(t, deferred.Deferred)
	header := aiEvaluationHeader{1, manifestHash, commit, hashConfig(m.ConfigFile()), account}
	interrupted, err := readAIEvaluationJournal(opts.JournalPath, header)
	require.NoError(t, err)
	otherJournal := opts
	otherJournal.JournalPath = filepath.Join(filepath.Dir(opts.JournalPath), "other-resume.json")
	require.NoError(t, atomicJSON(otherJournal.JournalPath, interrupted))
	_, err = reopened.ResumeAIEvaluation(ctx, otherJournal, submit)
	require.ErrorIs(t, err, ErrPending, "a deferred account marker belongs to the original journal")
	// Reproduce interruption after recording the deferral in the account
	// marker and before clearing the original journal's dispatch intent.
	stale := deferred.AIEvaluationSubmission
	stale.StartedAt = stale.StartedAt.Add(time.Millisecond)
	interrupted.Submission = &stale
	require.NoError(t, atomicJSON(opts.JournalPath, interrupted))
	_, err = reopened.ResumeAIEvaluation(ctx, opts, submit)
	require.ErrorIs(t, err, ErrInstanceChanged)
	interrupted.Submission = &deferred.AIEvaluationSubmission
	require.NoError(t, atomicJSON(opts.JournalPath, interrupted))
	lateBusy.Store(false)
	saved, err := reopened.ResumeAIEvaluation(ctx, opts, passive)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_result", saved.State)
	body, err = os.ReadFile(mountedFixture)
	require.NoError(t, err)
	require.Equal(t, *values.Local, string(body))
	require.EqualValues(t, 5, observations.Load())
	require.NotNil(t, saved.Submission)
	require.False(t, saved.Submission.SavedAt.IsZero())

	const afterSave = "another local change after the submitted fixture\n"
	require.NoError(t, os.WriteFile(mountedFixture, []byte(afterSave), 0600))
	after, err = m.ResumeAIEvaluation(ctx, opts, passive)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_result", after.State)
	body, err = os.ReadFile(mountedFixture)
	require.NoError(t, err)
	require.Equal(t, afterSave, string(body), "a resumed invocation must not repeat the native save")
	require.EqualValues(t, 5, observations.Load())

	interrupted, err = readAIEvaluationJournal(opts.JournalPath, header)
	require.NoError(t, err)
	interrupted.Submission.SavedAt = time.Time{}
	require.NoError(t, atomicJSON(opts.JournalPath, interrupted))
	beforeObservation := discoveries.Load()
	resumed, err := reopened.ResumeAIEvaluation(ctx, opts, passive)
	require.Greater(t, discoveries.Load(), beforeObservation, "the original save is observed even when its acknowledgement was lost")
	require.NoError(t, err)
	require.Equal(t, "fixture_save_unconfirmed", resumed.State)
	body, err = os.ReadFile(mountedFixture)
	require.NoError(t, err)
	require.Equal(t, afterSave, string(body), "a lost save acknowledgement must preserve later filesystem work")
	require.EqualValues(t, 5, observations.Load())

	// Without durable proof of a deferral, an account marker on its own
	// cannot authorize another filesystem write.
	interrupted.Submission = nil
	require.NoError(t, atomicJSON(opts.JournalPath, interrupted))
	resumed, err = reopened.ResumeAIEvaluation(ctx, opts, passive)
	require.NoError(t, err)
	require.Equal(t, "fixture_save_unconfirmed", resumed.State)
	require.NotNil(t, resumed.Submission)
	require.Equal(t, saved.Submission.StartedAt, resumed.Submission.StartedAt)
	body, err = os.ReadFile(mountedFixture)
	require.NoError(t, err)
	require.Equal(t, afterSave, string(body))
	require.EqualValues(t, 5, observations.Load())

	budgetOnly := opts
	budgetOnly.JournalPath = filepath.Join(filepath.Dir(opts.JournalPath), "quota-only.json")
	_, err = m.ResumeAIEvaluation(ctx, budgetOnly, call)
	require.NoError(t, err)
	_, err = m.ResumeAIEvaluation(ctx, budgetOnly, submit)
	require.ErrorIs(t, err, ErrPending, "a different journal must not be able to replay the execution")
	exhausted.Store(true)
	quota, err := m.ResumeAIEvaluation(ctx, budgetOnly, submit)
	require.NoError(t, err)
	require.Equal(t, "waiting_daily_budget", quota.State)
	require.Nil(t, quota.Submission)
	require.EqualValues(t, 6, observations.Load(), "exhausted budget must stop before the submit baseline or native mutation")

	exhausted.Store(false)
	legacy := AIEvaluationSubmission{StartedAt: saved.Submission.StartedAt}
	require.NoError(t, atomicJSON(submissionMarker, legacy))
	resumed, err = reopened.ResumeAIEvaluation(ctx, opts, submit)
	require.NoError(t, err)
	require.Equal(t, "fixture_save_unconfirmed", resumed.State)
	body, err = os.ReadFile(mountedFixture)
	require.NoError(t, err)
	require.Equal(t, afterSave, string(body), "a legacy marker grants no authority to replay a save")

	failureAvailable.Store(true)
	observed, err := reopened.ResumeAIEvaluation(ctx, opts, passive)
	require.NoError(t, err)
	require.Equal(t, "observing_original_task", observed.State)
	require.Equal(t, original.ID, observed.Original.TaskID)
	require.Equal(t, &fact, observed.Failure)
	require.Equal(t, saved.Submission.StartedAt, observed.Submission.StartedAt)
	require.EqualValues(t, 1, provisions.Load())
	require.EqualValues(t, 6, observations.Load(), "an observed original task must not trigger another save")
	body, err = os.ReadFile(mountedFixture)
	require.NoError(t, err)
	require.Equal(t, afterSave, string(body))
}
