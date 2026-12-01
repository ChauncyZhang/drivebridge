package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationBaselineSeparatesFrozenCheckpointFromProviderBytes(t *testing.T) {
	run := uuid.NewString()
	dir, err := model.AIEvaluationDirectory(run)
	require.NoError(t, err)
	const base = "Owner: original\n"
	const changed = "Owner: cloud\n"
	mountedDir := "个人目录/" + dir
	path := mountedDir + "/" + model.AIEvaluationFileName
	s, e, cloud, entry := plainFileSetup(t, path, base)
	defer s.Close()
	entry, err = s.ObserveEntry(bg, store.Observation{Remote: path, CloudName: model.AIEvaluationFileName, Kind: model.KindFile, Token: entry.Token})
	require.NoError(t, err)
	parent, err := s.ObserveEntry(bg, store.Observation{Remote: mountedDir, CloudName: dir, Kind: model.KindFolder, Token: "dedicated-parent"})
	require.NoError(t, err)
	cloud.items = []larkcli.DriveItem{{Token: parent.Token, Name: dir, Type: "folder", ParentToken: "provider-root"},
		{Token: entry.Token, Name: model.AIEvaluationFileName, Type: "file", ParentToken: parent.Token}}
	baseSum, remoteSum := sha256.Sum256([]byte(base)), sha256.Sum256([]byte(changed))
	request := model.AIEvaluationBaselineRequest{ExecutionID: run, BaseSHA256: hex.EncodeToString(baseSum[:]), RemoteSHA256: hex.EncodeToString(remoteSum[:])}
	baseRequest := request
	baseRequest.RemoteSHA256 = baseRequest.BaseSHA256
	checkpoint, err := e.ObserveAIEvaluationBaseline(bg, baseRequest)
	require.NoError(t, err)
	readsBeforeEdit := cloud.observations
	require.NoError(t, e.WithAIEvaluationMountBaseline(bg, run, checkpoint, func(ctx context.Context) error {
		cloud.file = []byte(changed)
		refresh, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, e.RefreshEntry(refresh, entry.ID), context.DeadlineExceeded)
		require.Equal(t, readsBeforeEdit, cloud.observations, "the ordinary refresh must wait while the fixture edit establishes its hold")
		cloud.file = []byte(base)
		return nil
	}))
	_, err = e.ObserveAIEvaluationBaseline(bg, request)
	require.ErrorIs(t, err, model.ErrUnknownResult)
	cloud.file = []byte(changed)
	proof, err := e.ObserveAIEvaluationBaseline(bg, request)
	require.NoError(t, err)
	require.Equal(t, entry.ID, proof.EntryID)
	require.Equal(t, entry.Generation, proof.Generation)
	require.Equal(t, entry.RemoteCheckpoint, proof.SnapshotID)
	require.Equal(t, request.BaseSHA256, proof.BaseSHA256)
	require.Equal(t, request.RemoteSHA256, proof.File.SHA256)
	require.NotEmpty(t, proof.File.ObservationID)
	current, err := s.Entry(bg, entry.ID)
	require.NoError(t, err)
	require.Equal(t, entry, current, "independent observation must not adopt the cloud version")
	require.Zero(t, cloud.writes)
	_, _, err = s.Stage(bg, entry.ID, nil, strings.NewReader("Owner: local\n"))
	require.NoError(t, err)
	reads := cloud.observations
	_, err = e.ObserveAIEvaluationBaseline(bg, request)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Equal(t, reads, cloud.observations)
	require.Zero(t, cloud.writes)
}

const evaluationRepairedMarkdown = "alpha new wording\n\nsection two\n"

func prepareEvaluationFileRepair(t *testing.T) (*store.Store, *Engine, *markdownFileCloud, model.AIEvaluationFileRequest, model.AIApplyReceipt, model.AIExpected) {
	t.Helper()
	run := uuid.NewString()
	dir, err := model.AIEvaluationDirectory(run)
	require.NoError(t, err)
	const base = "alpha one\n\nsection two\n"
	const local = "alpha <mark>new wording</mark>\n\nsection two\n"
	mountedDir := "个人目录/" + dir
	remote := mountedDir + "/" + model.AIEvaluationFileName
	s, e, cloud, entry := plainFileSetup(t, remote, base)
	t.Cleanup(func() { _ = s.Close() })
	entry, err = s.ObserveEntry(bg, store.Observation{Remote: remote, CloudName: model.AIEvaluationFileName, Kind: model.KindFile, Token: entry.Token})
	require.NoError(t, err)
	folder, err := s.ObserveEntry(bg, store.Observation{Remote: mountedDir, CloudName: dir, Kind: model.KindFolder, Token: "dedicated-parent"})
	require.NoError(t, err)
	cloud.items = []larkcli.DriveItem{{Token: folder.Token, Name: dir, Type: "folder"},
		{Token: entry.Token, Name: model.AIEvaluationFileName, Type: "file", ParentToken: folder.Token}}
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{entry.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(local))
	require.NoError(t, err)
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	require.NoError(t, err)
	var input model.AISource
	for _, source := range capture.Sources {
		if source.Ref == "local" {
			input = source
		}
	}
	require.NotEmpty(t, input.SHA256)
	validation, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: model.AIResponse{
		SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{
			Range: model.AISourceRange{SourceRef: "local", End: len(input.Body)}, BeforeSHA256: input.SHA256, Replacement: evaluationRepairedMarkdown,
		}},
	}})
	require.NoError(t, err)
	req := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected}
	receipt, err := e.ApplyAIPlan(bg, req)
	require.NoError(t, err)
	readback := model.AIEvaluationFileRequest{ExecutionID: run, EntryID: entry.ID, RequestID: receipt.RequestID}
	return s, e, cloud, readback, receipt, validation.Expected
}

func TestAIEvaluationFileRequiresFreshBytesForTheOriginalFixture(t *testing.T) {
	_, e, cloud, readback, receipt, expected := prepareEvaluationFileRepair(t)
	_, err := e.ObserveAIEvaluationFile(bg, readback)
	require.ErrorIs(t, err, model.ErrUnknownResult)
	require.NoError(t, e.SyncEntry(bg, readback.EntryID))
	writes := cloud.writes
	one, err := e.ObserveAIEvaluationFile(bg, readback)
	require.NoError(t, err)
	two, err := e.ObserveAIEvaluationFile(bg, readback)
	require.NoError(t, err)
	require.Equal(t, receipt, one.Completed.Receipt)
	require.Equal(t, receipt.CandidateHash, one.File.SHA256)
	recorded := one.RepairEvidence
	require.NotNil(t, recorded, "independent readback must carry the original upload dispatch proof")
	require.Equal(t, receipt.RequestID, recorded.RequestID)
	require.Equal(t, receipt.JobID, recorded.JobID)
	require.Equal(t, writes, recorded.Dispatches)
	require.True(t, recorded.ProviderResponse)
	require.Equal(t, expected.PolicyRevision, recorded.PolicyRevision)
	require.Equal(t, expected.Bundle, recorded.Bundle)
	b, err := json.Marshal(recorded)
	require.NoError(t, err)
	var witnessed struct {
		Plan *struct {
			ResponseSHA256 string `json:"response_sha256"`
			LocalSHA256    string `json:"local_sha256"`
			PolicySHA256   string `json:"policy_sha256"`
		} `json:"plan"`
	}
	require.NoError(t, json.Unmarshal(b, &witnessed))
	require.NotNil(t, witnessed.Plan, "the original admitted plan and policy must survive independent readback")
	require.Len(t, witnessed.Plan.ResponseSHA256, 64)
	expectedLocal := sha256.Sum256([]byte("alpha <mark>new wording</mark>\n\nsection two\n"))
	require.Equal(t, hex.EncodeToString(expectedLocal[:]), witnessed.Plan.LocalSHA256)
	require.Len(t, witnessed.Plan.LocalSHA256, 64)
	require.Len(t, witnessed.Plan.PolicySHA256, 64)
	require.Equal(t, recorded, two.RepairEvidence)
	require.NotEqual(t, one.File.ObservationID, two.File.ObservationID, "each proof must independently download the file")
	require.Equal(t, writes, cloud.writes)
	cloud.file = []byte("wrong actual bytes despite retained F3")
	_, err = e.ObserveAIEvaluationFile(bg, readback)
	require.ErrorIs(t, err, model.ErrUnknownResult)
	cloud.file = []byte(evaluationRepairedMarkdown)
	cloud.items[1].Token = "a-different-object-with-the-same-name"
	_, err = e.ObserveAIEvaluationFile(bg, readback)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	readback.ExecutionID = uuid.NewString()
	_, err = e.ObserveAIEvaluationFile(bg, readback)
	require.ErrorIs(t, err, model.ErrUnsupportedContent)
	require.Equal(t, writes, cloud.writes)
}

func evaluationDocumentFixture(t *testing.T) (*store.Store, *Engine, *fixtureCloud, model.Entry, string) {
	t.Helper()
	ctx := t.Context()
	s, engine, provider, _ := setup(t, model.KindDocx)
	run := uuid.NewString()
	dir, err := model.AIEvaluationDirectory(run)
	require.NoError(t, err)
	mountedDir, err := model.AIEvaluationMountedDirectory(run)
	require.NoError(t, err)
	parent, err := s.ObserveEntry(ctx, store.Observation{Remote: mountedDir, CloudName: dir, Kind: model.KindFolder, Token: "evaluation-parent"})
	require.NoError(t, err)
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: mountedDir + "/" + model.AIEvaluationFileName,
		CloudName: model.AIEvaluationDocumentName, Kind: model.KindDocx, Token: "evaluation-document"})
	require.NoError(t, err)
	provider.items = []larkcli.DriveItem{{Token: parent.Token, Name: dir, Type: "folder"},
		{Token: entry.Token, Name: entry.CloudName, Type: "docx", ParentToken: parent.Token}}
	initial, err := provider.FetchDoc(ctx, entry.Token, "")
	require.NoError(t, err)
	base, _, err := engine.saveDoc(ctx, initial)
	require.NoError(t, err)
	publish, err := s.OfferRemote(ctx, entry.ID, entry.Generation, base, base.Markdown)
	require.NoError(t, err)
	_, err = s.CommitPublication(ctx, publish)
	require.NoError(t, err)
	entry, err = s.Entry(ctx, entry.ID)
	require.NoError(t, err)
	return s, engine, provider, entry, run
}

func TestAIEvaluationDocumentBaselineUsesOriginalMountedRevision(t *testing.T) {
	ctx := t.Context()
	s, engine, provider, entry, run := evaluationDocumentFixture(t)
	base := string(entry.LocalCheckpoint)
	request := model.AIEvaluationBaselineRequest{ExecutionID: run, BaseSHA256: base, RemoteSHA256: base}
	proof, err := engine.ObserveAIEvaluationBaseline(ctx, request)
	require.NoError(t, err, "the original mounted Docx must supply a baseline")
	require.Equal(t, entry.ID, proof.EntryID)
	require.Equal(t, entry.RemoteCheckpoint, proof.SnapshotID)
	require.True(t, proof.Document.Valid())
	require.Equal(t, "1", proof.Document.Revision)
	provider.revision++
	_, err = engine.ObserveAIEvaluationBaseline(ctx, request)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	provider.revision--
	current, err := s.Entry(ctx, entry.ID)
	require.NoError(t, err)
	require.Equal(t, entry, current)
	require.Zero(t, provider.writes)

	local := "alpha <mark>new wording</mark>\n\nbeta two\n"
	_, job, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(local))
	require.NoError(t, err)
	require.ErrorIs(t, engine.SyncEntry(ctx, entry.ID), model.ErrUnsupportedContent)
	sum := sha256.Sum256([]byte(local))
	source := model.AIEvaluationFailureRequest{ExecutionID: run, Generation: job.Generation,
		Target:      model.AITarget{Type: "file_entry", MountID: entry.MountID, ProfileID: entry.ProfileID, EntryID: entry.ID},
		LocalSHA256: hex.EncodeToString(sum[:])}
	failure, err := s.EvaluationFailure(ctx, source)
	require.NoError(t, err)
	require.NotNil(t, failure, "the evaluation discovers the Docx validator's original failure")
	require.Equal(t, job.ID, failure.Target.JobID)
	require.Equal(t, job.Generation, failure.Generation)
	require.Zero(t, provider.writes)
}

func TestAIEvaluationDocumentBaselineSeparatesIndependentRemoteRevision(t *testing.T) {
	ctx := t.Context()
	s, engine, provider, entry, run := evaluationDocumentFixture(t)
	baseHash := string(entry.LocalCheckpoint)
	request := model.AIEvaluationBaselineRequest{ExecutionID: run, BaseSHA256: baseHash, RemoteSHA256: baseHash}
	baseline, err := engine.ObserveAIEvaluationBaseline(ctx, request)
	require.NoError(t, err)
	const remote = "alpha remote wording\n\nbeta two\n"
	sum := sha256.Sum256([]byte(remote))
	request.RemoteSHA256 = hex.EncodeToString(sum[:])
	_, err = engine.ObserveAIEvaluationBaseline(ctx, request)
	require.ErrorIs(t, err, model.ErrUnknownResult, "unchanged cloud content cannot prove the remote edit")

	err = engine.WithAIEvaluationMountBaseline(ctx, run, baseline, func(ctx context.Context) error {
		refresh, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, engine.RefreshEntry(refresh, entry.ID), context.DeadlineExceeded)
		provider.xml = strings.Replace(provider.xml, "alpha one", "alpha remote wording", 1)
		provider.revision++
		return nil
	})
	require.NoError(t, err)
	fresh, err := engine.ObserveAIEvaluationBaseline(ctx, request)
	require.NoError(t, err)
	require.Equal(t, baseline.EntryID, fresh.EntryID)
	require.Equal(t, baseline.Generation, fresh.Generation)
	require.Equal(t, baseline.SnapshotID, fresh.SnapshotID)
	require.Equal(t, baseline.BaseSHA256, fresh.BaseSHA256)
	require.Equal(t, request.RemoteSHA256, fresh.Document.SHA256)
	require.NotEqual(t, baseline.Document.Revision, fresh.Document.Revision)
	require.NotEqual(t, baseline.Document.XMLSHA256, fresh.Document.XMLSHA256)
	current, err := s.Entry(ctx, entry.ID)
	require.NoError(t, err)
	require.Equal(t, entry, current, "reading the new cloud revision keeps the original merge checkpoint")

	provider.revision--
	_, err = engine.ObserveAIEvaluationBaseline(ctx, request)
	require.ErrorIs(t, err, model.ErrVersionChanged, "changed bytes under the old revision cannot prove the remote edit")
	_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("local edit\n"))
	require.NoError(t, err)
	update := func(context.Context) error { t.Fatal("a superseded local checkpoint cannot dispatch"); return nil }
	require.ErrorIs(t, engine.WithAIEvaluationMountBaseline(ctx, run, baseline, update), model.ErrVersionChanged)
	require.Zero(t, provider.writes)
}

func TestAIEvaluationDocumentRemoteOperationPreservesOriginalCheckpoint(t *testing.T) {
	ctx := t.Context()
	s, engine, provider, entry, run := evaluationDocumentFixture(t)
	baseHash := string(entry.LocalCheckpoint)
	request := model.AIEvaluationBaselineRequest{ExecutionID: run, BaseSHA256: baseHash, RemoteSHA256: baseHash}
	baseline, err := engine.ObserveAIEvaluationBaseline(ctx, request)
	require.NoError(t, err)
	const remote = "alpha remote wording\n\nbeta two\n"
	sum := sha256.Sum256([]byte(remote))
	request.RemoteSHA256 = hex.EncodeToString(sum[:])
	provider.loseResponse = true
	var operation model.Operation
	err = engine.WithAIEvaluationMountBaseline(ctx, run, baseline, func(ctx context.Context) error {
		var err error
		operation, err = engine.PlanAIEvaluationDocumentEdit(ctx, run, baseline, remote)
		require.NoError(t, err)
		require.Equal(t, model.OperationBlockReplace, operation.Kind)
		_, err = engine.PlanAIEvaluationDocumentEdit(ctx, uuid.NewString(), baseline, remote)
		require.Error(t, err)
		_, err = provider.ApplyDoc(ctx, entry.Token, baseline.Document.Revision, []model.Operation{operation})
		require.ErrorIs(t, err, model.ErrUnknownResult)
		return nil
	})
	require.NoError(t, err)
	actual, err := engine.ObserveAIEvaluationDocumentEdit(ctx, request, operation)
	require.NoError(t, err)
	require.Equal(t, "2", actual.Revision)
	require.Equal(t, request.RemoteSHA256, actual.SHA256)
	require.Equal(t, 1, provider.writes)
	current, err := s.Entry(ctx, entry.ID)
	require.NoError(t, err)
	require.Equal(t, entry, current)

	original := provider.xml
	provider.xml = strings.Replace(original, `id="b"`, `id="replaced-anchor"`, 1)
	require.NotEqual(t, original, provider.xml)
	_, err = engine.ObserveAIEvaluationDocumentEdit(ctx, request, operation)
	require.Error(t, err, "the remote operation cannot claim an unrelated change to a still-visible block identity")
	require.Equal(t, 1, provider.writes)

	provider.xml = original
	const local = "alpha local wording\n\nbeta two\n"
	_, job, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(local))
	require.NoError(t, err)
	require.ErrorIs(t, engine.SyncEntry(ctx, entry.ID), model.ErrVersionChanged)
	localDigest := sha256.Sum256([]byte(local))
	failure, err := s.EvaluationFailure(ctx, model.AIEvaluationFailureRequest{ExecutionID: run, Generation: job.Generation,
		Target:      model.AITarget{Type: "file_entry", MountID: entry.MountID, ProfileID: entry.ProfileID, EntryID: entry.ID},
		LocalSHA256: hex.EncodeToString(localDigest[:]), RequireConflict: true})
	require.NoError(t, err)
	require.NotNil(t, failure, "the real overlapping save must expose its original conflict")
	require.NotEmpty(t, failure.Target.ConflictID)
	require.Equal(t, 1, provider.writes)
}

func prepareEvaluationDocumentRepair(t *testing.T, tail string) (*store.Store, *Engine, *fixtureCloud, model.AIEvaluationFileRequest, model.AIApplyReceipt) {
	t.Helper()
	ctx := t.Context()
	s, engine, provider, entry, run := evaluationDocumentFixture(t)
	settings := config.DefaultAISettings()
	settings.Mode, settings.PolicyRevision = "auto", 1
	settings.AllowedMounts = []model.MountID{entry.MountID}
	engine.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	_, job, err := s.Stage(ctx, entry.ID, nil, strings.NewReader("alpha <mark>new wording</mark>\n\n"+tail+"\n"))
	require.NoError(t, err)
	capture, err := engine.CaptureAI(ctx, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	require.NoError(t, err)
	var local model.AISource
	for _, source := range capture.Sources {
		if source.Ref == "local" {
			local = source
		}
	}
	require.NotEmpty(t, local.SHA256)
	validation, err := engine.ValidateAIPlan(ctx, model.AIPlanRequest{Expected: capture.Expected, Response: model.AIResponse{
		SchemaVersion: "1", Kind: "convert", Assessment: "repairable",
		Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)},
			BeforeSHA256: local.SHA256, Replacement: "alpha new wording\n\n" + tail + "\n"}},
	}})
	require.NoError(t, err)
	receipt, err := engine.ApplyAIPlan(ctx, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID,
		CandidateHash: validation.CandidateHash, Expected: capture.Expected})
	require.NoError(t, err)
	return s, engine, provider, model.AIEvaluationFileRequest{ExecutionID: run, EntryID: entry.ID, RequestID: receipt.RequestID}, receipt
}

func TestAIEvaluationDocumentReadbackChecksFreshRevisionAndContent(t *testing.T) {
	ctx := t.Context()
	s, engine, provider, request, receipt := prepareEvaluationDocumentRepair(t, "beta two")
	require.NoError(t, engine.SyncEntry(ctx, request.EntryID))
	complete, err := engine.CompletedAIRepair(ctx, request.RequestID)
	require.NoError(t, err)

	confirmed, err := s.Entry(ctx, request.EntryID)
	require.NoError(t, err)
	writes := provider.writes
	proof, err := engine.ObserveAIEvaluationFile(ctx, request)
	require.NoError(t, err, "the external result must be read as a document")
	require.Equal(t, complete, proof.Completed)
	require.NotNil(t, proof.Document)
	require.NotNil(t, proof.RepairEvidence, "the accepted Docx repair needs its own dispatch evidence")
	require.Equal(t, writes, proof.RepairEvidence.Dispatches)
	require.True(t, proof.RepairEvidence.ProviderResponse)
	require.True(t, proof.RepairEvidence.Matches(receipt))
	require.NotNil(t, proof.RepairEvidence.Plan)
	require.True(t, proof.RepairEvidence.Plan.Autonomous)
	require.Equal(t, model.FileIdentity{}, proof.File)
	observed, ok := proof.ContentObservation()
	require.True(t, ok)
	require.Equal(t, complete.OutputHash, observed.SHA256)
	snapshot, err := s.Snapshot(ctx, complete.FinalSnapshot)
	require.NoError(t, err)
	require.Equal(t, snapshot.Revision, proof.Document.Revision)
	require.Equal(t, string(snapshot.XML), proof.Document.XMLSHA256)
	second, err := engine.ObserveAIEvaluationFile(ctx, request)
	require.NoError(t, err)
	require.NotEqual(t, observed.ObservationID, second.Document.ObservationID, "readback must issue a fresh observation")
	require.Equal(t, proof.RepairEvidence, second.RepairEvidence, "repeated readback cannot change dispatch history")

	provider.revision++
	_, err = engine.ObserveAIEvaluationFile(ctx, request)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	provider.revision--
	xml := provider.xml
	provider.xml = strings.Replace(xml, `id="b"`, `id="another-block"`, 1)
	require.NotEqual(t, xml, provider.xml)
	_, err = engine.ObserveAIEvaluationFile(ctx, request)
	require.ErrorIs(t, err, model.ErrUnknownResult, "the same Markdown projection cannot hide changed block identity")
	provider.xml = xml
	provider.items[1].ParentToken = "different-parent"
	_, err = engine.ObserveAIEvaluationFile(ctx, request)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	current, err := s.Entry(ctx, request.EntryID)
	require.NoError(t, err)
	require.Equal(t, confirmed, current, "observation must not adopt a new cloud snapshot")
	require.Equal(t, writes, provider.writes, "readback must not write to the provider")
}

type evaluationDocReplySource struct {
	*fixtureCloud
	transportError error
}

func (c evaluationDocReplySource) ApplyDoc(ctx context.Context, token, revision string, ops []model.Operation) (cloud.ApplyResult, error) {
	result, err := c.fixtureCloud.ApplyDoc(ctx, token, revision, ops)
	if err != nil {
		return result, err
	}
	return result, c.transportError
}

func TestAIEvaluationDocumentDispatchEvidenceSeparatesAcceptedUnknownAndZero(t *testing.T) {
	for _, scenario := range []string{"multiple_steps", "lost_then_reopened", "already_equal", "unattributed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			tail := "beta two"
			if scenario == "multiple_steps" {
				tail = "beta revised"
			}
			s, engine, provider, req, receipt := prepareEvaluationDocumentRepair(t, tail)
			transport := evaluationDocReplySource{fixtureCloud: provider}
			switch scenario {
			case "lost_then_reopened":
				transport.transportError = larkcli.ErrUnknownResult
				provider.applyHook = func() { provider.readErr = io.ErrUnexpectedEOF }
			case "already_equal":
				provider.xml = strings.Replace(provider.xml, "alpha one", "alpha new wording", 1)
				provider.revision++
			case "unattributed":
				transport.transportError = io.ErrUnexpectedEOF
			}
			engine.source = phasedSource{Source: transport}
			syncErr := engine.SyncEntry(ctx, req.EntryID)
			if scenario == "lost_then_reopened" {
				require.ErrorIs(t, syncErr, io.ErrUnexpectedEOF)
				require.Equal(t, 1, provider.writes)
				journal, err := s.Journal(ctx, receipt.JobID)
				require.NoError(t, err)
				require.Len(t, journal.Operations, 1)
				require.Empty(t, journal.Results)
				provider.readErr = nil
				scope, err := s.Scope(ctx)
				require.NoError(t, err)
				require.NoError(t, s.Close())
				reopened, err := store.Open(provider.directory)
				require.NoError(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				require.NoError(t, reopened.BindScope(ctx, scope))
				deps := engine.deps
				deps.Store, deps.Source = reopened, transport
				deps.Publisher = PublisherFunc(func(ctx context.Context, candidate model.PublishCandidate) error {
					_, err := reopened.CommitPublication(ctx, candidate)
					return err
				})
				engine, err = New(deps, Options{Now: func() time.Time { return time.Now().Add(time.Hour) }})
				require.NoError(t, err)
				syncErr = engine.SyncEntry(ctx, req.EntryID)
			}
			require.NoError(t, syncErr)
			proof, err := engine.ObserveAIEvaluationFile(ctx, req)
			require.NoError(t, err)
			require.NotNil(t, proof.Document)
			if scenario == "unattributed" {
				require.Nil(t, proof.RepairEvidence, "readback without a proven launch does not establish dispatch count")
				require.Equal(t, 1, provider.writes)
				return
			}
			evidence := proof.RepairEvidence
			require.NotNil(t, evidence)
			require.True(t, evidence.Matches(receipt))
			require.NotNil(t, evidence.DocumentOperations)
			require.Equal(t, provider.writes, evidence.Dispatches)
			switch scenario {
			case "multiple_steps":
				require.Greater(t, evidence.Dispatches, 1)
				require.Equal(t, evidence.Dispatches, evidence.DocumentOperations.Acknowledged)
				require.True(t, evidence.ProviderResponse)
			case "already_equal":
				require.Zero(t, evidence.Dispatches)
				require.Zero(t, evidence.DocumentOperations.Acknowledged)
				require.False(t, evidence.ProviderResponse)
			case "lost_then_reopened":
				require.Equal(t, 1, evidence.Dispatches, "readback after restart must not dispatch a second operation")
				require.Zero(t, evidence.DocumentOperations.Acknowledged)
				require.False(t, evidence.ProviderResponse)
			}
		})
	}
}

type evaluationLostUploadReply struct {
	*markdownFileCloud
}

func (c evaluationLostUploadReply) UploadFile(ctx context.Context, parent, token, name string, r io.Reader) (larkcli.UploadResult, error) {
	result, err := c.markdownFileCloud.UploadFile(ctx, parent, token, name, r)
	return result, errors.Join(err, larkcli.ErrUnknownResult)
}

func TestAIEvaluationFileUploadEvidenceKeepsUnknownAndZeroSeparate(t *testing.T) {
	t.Run("already equal", func(t *testing.T) {
		_, e, cloud, req, _, _ := prepareEvaluationFileRepair(t)
		cloud.file = []byte(evaluationRepairedMarkdown)
		require.NoError(t, e.SyncEntry(t.Context(), req.EntryID))
		proof, err := e.ObserveAIEvaluationFile(t.Context(), req)
		require.NoError(t, err)
		require.NotNil(t, proof.RepairEvidence)
		require.Zero(t, cloud.writes)
		require.Zero(t, proof.RepairEvidence.Dispatches)
		require.False(t, proof.RepairEvidence.ProviderResponse)
	})
	t.Run("original transport response lost across restart", func(t *testing.T) {
		s, e, cloud, req, _, _ := prepareEvaluationFileRepair(t)
		e.source = evaluationLostUploadReply{cloud}
		cloud.failReadback = true
		require.Error(t, e.SyncEntry(t.Context(), req.EntryID))
		require.Equal(t, 1, cloud.writes)
		scope, err := s.Scope(t.Context())
		require.NoError(t, err)
		require.NoError(t, s.Close())

		cloud.failReadback = false
		reopened, err := store.Open(cloud.directory)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		require.NoError(t, reopened.BindScope(t.Context(), scope))
		deps := e.deps
		deps.Store = reopened
		deps.Publisher = PublisherFunc(func(ctx context.Context, p model.PublishCandidate) error {
			_, err := reopened.CommitPublication(ctx, p)
			return err
		})
		opts := e.opt
		opts.Now = func() time.Time { return time.Now().Add(time.Minute) }
		resumed, err := New(deps, opts)
		require.NoError(t, err)
		require.NoError(t, resumed.SyncEntry(t.Context(), req.EntryID))
		proof, err := resumed.ObserveAIEvaluationFile(t.Context(), req)
		require.NoError(t, err)
		require.NotNil(t, proof.RepairEvidence)
		require.Equal(t, 1, cloud.writes)
		require.Equal(t, 1, proof.RepairEvidence.Dispatches)
		require.False(t, proof.RepairEvidence.ProviderResponse)
	})
	t.Run("original plan with no dispatch record", func(t *testing.T) {
		s, e, cloud, req, receipt, _ := prepareEvaluationFileRepair(t)
		job, _, err := s.Prepare(t.Context(), receipt.JobID)
		require.NoError(t, err)
		require.NoError(t, s.RecordPlan(t.Context(), job.ID, nil, job.Local))
		cloud.file = []byte(evaluationRepairedMarkdown)
		require.NoError(t, e.SyncEntry(t.Context(), req.EntryID))
		proof, err := e.ObserveAIEvaluationFile(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, receipt.CandidateHash, proof.File.SHA256)
		require.Nil(t, proof.RepairEvidence, "a persisted intent cannot establish a zero count or an actual launch")
		require.Zero(t, cloud.writes)
	})
}
