package manager

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

type evaluationProvisionDocumentFixture struct {
	evaluationProvisionTestSource
	documentXML []byte
	documents   int
}

func (s *evaluationProvisionDocumentFixture) CreateDoc(_ context.Context, parent, title string, xml []byte) (cloud.Document, error) {
	require.Equal(s.t, "new-folder", parent)
	require.Equal(s.t, model.AIEvaluationDocumentName, title)
	s.documents++
	s.documentXML = append([]byte(nil), xml...)
	return cloud.Document{Token: "new-document"}, model.ErrUnknownResult
}

func (s *evaluationProvisionDocumentFixture) List(ctx context.Context, parent string) ([]larkcli.DriveItem, error) {
	if parent == "new-folder" && s.documents != 0 {
		return []larkcli.DriveItem{{Token: "new-document", Name: model.AIEvaluationDocumentName, Type: "docx", ParentToken: parent}}, nil
	}
	return s.evaluationProvisionTestSource.List(ctx, parent)
}

func TestAIEvaluationDocumentProvisionUsesTheOriginalCloudObject(t *testing.T) {
	ctx := t.Context()
	req := evaluationProvisionIPCRequest{Run: AIEvaluationFilePreparation{ExecutionID: uuid.NewString()}, Kind: model.KindDocx,
		Base: "Original name\n\nKeep footer\n"}
	dir, err := model.AIEvaluationDirectory(req.Run.ExecutionID)
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "document.json")
	provider := &evaluationProvisionDocumentFixture{evaluationProvisionTestSource: evaluationProvisionTestSource{t: t, dir: dir}}
	read := func(_ context.Context, execution, parent, token, want string) (model.AIEvaluationDocumentRead, error) {
		require.Equal(t, req.Run.ExecutionID, execution)
		require.Equal(t, "new-folder", parent)
		require.Equal(t, "new-document", token)
		view, err := markdown.Decode(provider.documentXML, "12")
		require.NoError(t, err)
		require.Equal(t, req.Base, string(view.Markdown))
		require.Equal(t, digestEvaluationBytes(view.Markdown), want)
		provider.reads++
		if provider.reads == 1 {
			return model.AIEvaluationDocumentRead{}, model.ErrUnknownResult
		}
		now := time.Now().UTC()
		return model.AIEvaluationDocumentRead{Revision: "12", XMLSHA256: digestEvaluationBytes(view.XML),
			AIEvaluationContentObservation: model.AIEvaluationContentObservation{ObservationID: uuid.NewString(), SHA256: want,
				StartedAt: now, CompletedAt: now}}, nil
	}
	idle := func(context.Context) (bool, error) { return true, nil }
	first, err := provisionAIEvaluationDocument(ctx, path, req, provider, read, idle)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_base_readback", first.State)
	require.Nil(t, first.Proof)
	busy := func(context.Context) (bool, error) { return false, nil }
	second, err := provisionAIEvaluationDocument(ctx, path, req, provider, read, busy)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_base_mount", second.State)
	require.NotNil(t, second.Proof)
	require.Equal(t, model.FileIdentity{}, second.Proof.File)
	require.Equal(t, "12", second.Proof.Document.Revision)
	retained, err := provisionAIEvaluationDocument(ctx, path, req, provider, read, idle)
	require.NoError(t, err)
	require.Equal(t, second, retained)
	require.Equal(t, 1, provider.mkdirs)
	require.Equal(t, 1, provider.documents)
	require.Zero(t, provider.uploads)
	req.Kind = ""
	_, err = provisionAIEvaluationBase(ctx, path, req, provider, nil, idle)
	require.ErrorIs(t, err, ErrInstanceChanged, "ordinary files cannot claim this execution's document journal")
}

func TestAIEvaluationProvisionResumesTheOriginalProviderFile(t *testing.T) {
	ctx := t.Context()
	request := evaluationProvisionIPCRequest{SourceCommit: strings.Repeat("a", 40), AccountSHA256: strings.Repeat("b", 64),
		ManifestSHA256: strings.Repeat("c", 64), Run: AIEvaluationFilePreparation{ExecutionID: uuid.NewString(), Slot: ai.AutonomyRunSlot{CaseID: "merge-same-line-compatible", Layer: "model", Platform: "portable", Repetition: 1}},
		Base: "Release notes pending\n\nStable footer\n"}
	dir, err := model.AIEvaluationDirectory(request.Run.ExecutionID)
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "provider.json")
	provider := &evaluationProvisionTestSource{t: t, dir: dir}
	read := func(_ context.Context, execution, folder, file, expected string) (model.FileIdentity, error) {
		require.Equal(t, request.Run.ExecutionID, execution)
		require.Equal(t, "new-folder", folder)
		require.Equal(t, "new-file", file)
		require.Equal(t, digestEvaluationBytes([]byte(provider.body)), expected)
		provider.reads++
		if provider.reads == 1 {
			return model.FileIdentity{}, model.ErrUnknownResult
		}
		now := time.Now().UTC()
		return model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(), SHA256: expected, StartedAt: now, CompletedAt: now}, nil
	}
	idle := func(context.Context) (bool, error) { return true, nil }
	first, err := provisionAIEvaluationBase(ctx, path, request, provider, read, idle)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_base_readback", first.State)
	require.Nil(t, first.Proof)
	require.Equal(t, 1, provider.mkdirs)
	require.Equal(t, 1, provider.uploads)
	require.Equal(t, request.Base, provider.body)
	foregroundBusy := func(context.Context) (bool, error) { return false, nil }
	second, err := provisionAIEvaluationBase(ctx, path, request, provider, read, foregroundBusy)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_base_mount", second.State)
	require.NotNil(t, second.Proof)
	require.Equal(t, digestEvaluationBytes([]byte(request.Base)), second.Proof.File.SHA256)
	retained, err := provisionAIEvaluationBase(ctx, path, request, provider, read, idle)
	require.NoError(t, err)
	require.Equal(t, second, retained)
	require.Equal(t, 1, provider.mkdirs)
	require.Equal(t, 1, provider.uploads)
	require.Equal(t, 2, provider.reads)

	request.Base = "foreign bytes\n"
	_, err = provisionAIEvaluationBase(ctx, path, request, provider, read, idle)
	require.ErrorIs(t, err, ErrInstanceChanged)

	request.Base = provider.body
	_, err = provisionAIEvaluationBase(ctx, filepath.Join(root, "other.json"), request, provider, read, idle)
	require.ErrorIs(t, err, model.ErrIdentityChanged, "a matching name without the original creation receipt grants no ownership")
	require.Equal(t, 1, provider.mkdirs)
	require.Equal(t, 1, provider.uploads)
}

func TestAIEvaluationProvisionNeverReplaysAnUnconfirmedFolder(t *testing.T) {
	req := evaluationProvisionIPCRequest{Run: AIEvaluationFilePreparation{ExecutionID: uuid.NewString()}, Base: "fixture\n"}
	dir, err := model.AIEvaluationDirectory(req.Run.ExecutionID)
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "provider.json")
	provider := &evaluationProvisionTestSource{t: t, dir: dir, unknownFolder: true}
	read := func(context.Context, string, string, string, string) (model.FileIdentity, error) {
		t.Fatal("a provider identity is required before any body readback")
		return model.FileIdentity{}, model.ErrIdentityChanged
	}
	result, err := provisionAIEvaluationBase(t.Context(), path, req, provider, read, func(context.Context) (bool, error) { return false, nil })
	require.NoError(t, err)
	require.Equal(t, "waiting_upload_queue", result.State)
	require.Zero(t, provider.mkdirs)
	idle := func(context.Context) (bool, error) { return true, nil }
	for range 2 {
		result, err = provisionAIEvaluationBase(t.Context(), path, req, provider, read, idle)
		require.NoError(t, err)
		require.Equal(t, "fixture_folder_unconfirmed", result.State)
		require.Nil(t, result.Proof)
	}
	require.Equal(t, 1, provider.mkdirs)
	require.Zero(t, provider.uploads)
}

func TestAIEvaluationRemoteEditRetainsTheOriginalMountCheckpoint(t *testing.T) {
	ctx := t.Context()
	req := evaluationProvisionIPCRequest{Run: AIEvaluationFilePreparation{ExecutionID: uuid.NewString()}, Base: "original base\n"}
	dir, err := model.AIEvaluationDirectory(req.Run.ExecutionID)
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "evaluation-fixtures", req.Run.ExecutionID+".json")
	provider := &evaluationProvisionTestSource{t: t, dir: dir}
	idle := func(context.Context) (bool, error) { return true, nil }
	read := func(_ context.Context, execution, folder, file, expected string) (model.FileIdentity, error) {
		require.Equal(t, req.Run.ExecutionID, execution)
		require.Equal(t, "new-folder", folder)
		require.Equal(t, "new-file", file)
		if got := digestEvaluationBytes([]byte(provider.body)); got != expected || provider.hideRemote && provider.remoteUploads != 0 {
			return model.FileIdentity{}, model.ErrUnknownResult
		}
		now := time.Now().UTC()
		return model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(), SHA256: expected, StartedAt: now, CompletedAt: now}, nil
	}
	provisioned, err := provisionAIEvaluationBase(ctx, path, req, provider, read, idle)
	require.NoError(t, err)
	require.NotNil(t, provisioned.Proof)
	base := provisioned.Proof.File.SHA256
	observed, err := read(ctx, req.Run.ExecutionID, "new-folder", "new-file", base)
	require.NoError(t, err)
	mounted := model.AIEvaluationFileBaseline{EntryID: model.EntryID(uuid.NewString()), SnapshotID: model.SnapshotID(uuid.NewString()), Generation: 7,
		BaseSHA256: base, File: observed, ObjectSHA256: provisioned.Proof.ObjectSHA256, ParentSHA256: provisioned.Proof.ParentSHA256}
	request := evaluationRemoteEditIPCRequest{Provision: req, Mounted: mounted, Remote: "independent remote edit\n", CanDispatch: true}
	projected, err := model.AIEvaluationMountedDirectory(req.Run.ExecutionID)
	require.NoError(t, err)
	entry := model.Entry{ID: mounted.EntryID, Kind: model.KindFile, Remote: projected + "/" + model.AIEvaluationFileName,
		Token: "new-file", Generation: mounted.Generation, RemoteCheckpoint: mounted.SnapshotID}
	provider.beforeRemote = func() {
		require.True(t, evaluationRemoteRefreshHeld(root, entry, time.Now().UTC()), "the exact old checkpoint must be reserved before the upload starts")
		other := entry
		other.Generation++
		require.False(t, evaluationRemoteRefreshHeld(root, other, time.Now().UTC()))
	}
	provider.hideRemote = true
	first, err := stageAIEvaluationRemote(ctx, path, request, provider, read, idle)
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_remote_readback", first.State)
	require.Equal(t, 1, provider.remoteUploads)
	nextDay := time.Now().UTC().Add(24 * time.Hour)
	require.True(t, evaluationRemoteRefreshHeld(root, entry, nextDay),
		"an unknown upload must keep the exact baseline across a restart or a UTC budget reset")
	provider.hideRemote = false
	request.CanDispatch = false
	foregroundBusy := func(context.Context) (bool, error) { return false, nil }
	second, err := stageAIEvaluationRemote(ctx, path, request, provider, read, foregroundBusy)
	require.NoError(t, err)
	require.Equal(t, "fixture_remote_staged", second.State)
	require.NotNil(t, second.Baseline)
	require.True(t, evaluationBaselineFollowsMount(*second.Baseline, mounted))
	require.Equal(t, digestEvaluationBytes([]byte(request.Remote)), second.Baseline.File.SHA256)
	third, err := stageAIEvaluationRemote(ctx, path, request, provider, read, idle)
	require.NoError(t, err)
	require.Equal(t, second, third)
	require.Equal(t, 1, provider.remoteUploads, "lost reply must be recovered by exact readback")
	require.True(t, evaluationRemoteRefreshHeld(root, entry, nextDay),
		"an observed remote edit must wait for the original native save")
	saved, replacedSnapshot, replacedFile := entry, entry, entry
	saved.Generation++
	replacedSnapshot.RemoteCheckpoint = model.SnapshotID(uuid.NewString())
	replacedFile.Token = "other-file"
	for _, superseded := range []model.Entry{saved, replacedSnapshot, replacedFile} {
		require.False(t, evaluationRemoteRefreshHeld(root, superseded, nextDay))
	}
	entry.Remote = "个人目录/business.md"
	require.False(t, evaluationRemoteRefreshHeld(root, entry, nextDay))
}

func TestAIEvaluationRemoteDocumentEditRetainsOriginalOperationAcrossRestart(t *testing.T) {
	ctx := t.Context()
	run := uuid.NewString()
	dir, err := model.AIEvaluationDirectory(run)
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	journal := filepath.Join(root, "evaluation-fixtures", run+".json")
	req := evaluationProvisionIPCRequest{Run: AIEvaluationFilePreparation{ExecutionID: run}, Kind: model.KindDocx, Base: "Original base\n"}
	provider := &evaluationProvisionDocumentFixture{evaluationProvisionTestSource: evaluationProvisionTestSource{t: t, dir: dir}}
	doc := func(revision, hash string) model.AIEvaluationDocumentRead {
		now := time.Now().UTC()
		return model.AIEvaluationDocumentRead{Revision: revision, XMLSHA256: digestEvaluationBytes([]byte(revision)),
			AIEvaluationContentObservation: model.AIEvaluationContentObservation{StartedAt: now, CompletedAt: now, SHA256: hash, ObservationID: uuid.NewString()}}
	}
	provisioned, err := provisionAIEvaluationDocument(ctx, journal, req, provider,
		func(_ context.Context, _, _, _, hash string) (model.AIEvaluationDocumentRead, error) {
			return doc("12", hash), nil
		},
		func(context.Context) (bool, error) { return true, nil })
	require.NoError(t, err)
	base := provisioned.Proof
	mounted := model.AIEvaluationFileBaseline{EntryID: model.EntryID(uuid.NewString()), Generation: 7, SnapshotID: model.SnapshotID(uuid.NewString()),
		BaseSHA256: base.Document.SHA256, ObjectSHA256: base.ObjectSHA256, ParentSHA256: base.ParentSHA256, Document: doc("12", base.Document.SHA256)}
	request := evaluationRemoteEditIPCRequest{Provision: req, Mounted: mounted, Remote: "Independent remote edit\n", CanDispatch: true}
	operation := model.Operation{ID: uuid.NewString(), Kind: model.OperationBlockReplace, BlockID: "paragraph",
		Route: cloud.ShortcutXMLRoute, CapabilityID: "tested", Payload: []byte(`{"xml":"<p>Independent remote edit</p>","context_hash":"before-view","before_hash":"old","after_hash":"new"}`)}
	projected, err := model.AIEvaluationMountedDirectory(run)
	require.NoError(t, err)
	entry := model.Entry{ID: mounted.EntryID, Kind: model.KindDocx, Remote: projected + "/" + model.AIEvaluationFileName, CloudName: model.AIEvaluationDocumentName,
		Token: "new-document", Generation: mounted.Generation, RemoteCheckpoint: mounted.SnapshotID}
	var plans, sends int
	allowRead := false
	fixture := evaluationRemoteFixture{
		plan: func(context.Context) (model.Operation, error) {
			plans++
			return operation, nil
		},
		read: func(_ context.Context, j evaluationProviderJournal, hash string) (AIEvaluationProvisionedBase, error) {
			if j.Remote == nil {
				require.Equal(t, mounted.BaseSHA256, hash)
				return AIEvaluationProvisionedBase{Document: doc("12", hash)}, nil
			}
			require.Equal(t, evaluationDigest(operation), evaluationDigest(*j.Remote.Operation))
			if !allowRead {
				return AIEvaluationProvisionedBase{}, model.ErrUnknownResult
			}
			return AIEvaluationProvisionedBase{Document: doc("13", hash)}, nil
		},
		send: func(_ context.Context, j evaluationProviderJournal) error {
			sends++
			require.Equal(t, evaluationDigest(operation), evaluationDigest(*j.Remote.Operation))
			require.True(t, evaluationRemoteRefreshHeld(root, entry, time.Now().UTC()))
			foreign := entry
			foreign.Generation++
			require.False(t, evaluationRemoteRefreshHeld(root, foreign, time.Now().UTC()))
			return model.ErrUnknownResult
		},
	}
	first, err := stageEvaluationRemoteFixture(ctx, journal, request, fixture, func(context.Context) (bool, error) { return true, nil })
	require.NoError(t, err)
	require.Equal(t, "awaiting_fixture_remote_readback", first.State)
	require.Nil(t, first.Baseline)
	request.CanDispatch, allowRead = false, true
	resume := func() (evaluationRemoteEditResult, error) {
		return stageEvaluationRemoteFixture(ctx, journal, request, fixture, func(context.Context) (bool, error) { return false, nil })
	}
	second, err := resume()
	require.NoError(t, err)
	require.Equal(t, "fixture_remote_staged", second.State)
	require.True(t, evaluationRemoteBaselineFollowsMount(*second.Baseline, mounted))
	require.False(t, evaluationBaselineFollowsMount(*second.Baseline, mounted))
	require.Equal(t, "13", second.Baseline.Document.Revision)
	require.Equal(t, digestEvaluationBytes([]byte(request.Remote)), second.Baseline.Document.SHA256)
	repeated, err := resume()
	require.NoError(t, err)
	require.Equal(t, second, repeated)
	require.Equal(t, 1, plans)
	require.Equal(t, 1, sends)
	require.True(t, evaluationRemoteRefreshHeld(root, entry, time.Now().UTC().Add(24*time.Hour)))
	entry.Generation++
	require.False(t, evaluationRemoteRefreshHeld(root, entry, time.Now().UTC()))
}

type evaluationProvisionTestSource struct {
	t                      *testing.T
	dir, body              string
	mkdirs, uploads, reads int
	unknownFolder          bool
	remoteUploads          int
	hideRemote             bool
	beforeRemote           func()
}

func (s *evaluationProvisionTestSource) List(_ context.Context, parent string) ([]larkcli.DriveItem, error) {
	if parent == "" {
		if s.mkdirs == 0 {
			return nil, nil
		}
		return []larkcli.DriveItem{{Token: "new-folder", Name: s.dir, Type: "folder", ParentToken: "provider-root"}}, nil
	}
	require.Equal(s.t, "new-folder", parent)
	if s.uploads == 0 {
		return nil, nil
	}
	return []larkcli.DriveItem{{Token: "new-file", Name: model.AIEvaluationFileName, Type: "file", ParentToken: parent}}, nil
}

func (s *evaluationProvisionTestSource) CreateFolder(_ context.Context, parent, name string) (string, error) {
	require.Empty(s.t, parent)
	require.Equal(s.t, s.dir, name)
	s.mkdirs++
	if s.unknownFolder {
		return "", model.ErrUnknownResult
	}
	return "new-folder", nil
}

func (s *evaluationProvisionTestSource) UploadFile(_ context.Context, parent, token, name string, r io.Reader) (larkcli.UploadResult, error) {
	require.Equal(s.t, "new-folder", parent)
	require.Equal(s.t, model.AIEvaluationFileName, name)
	body, err := io.ReadAll(r)
	require.NoError(s.t, err)
	if token == "" {
		s.uploads++
	} else {
		require.Equal(s.t, "new-file", token)
		if s.beforeRemote != nil {
			s.beforeRemote()
		}
		s.remoteUploads++
	}
	s.body = string(body)
	return larkcli.UploadResult{FileToken: "new-file", Size: int64(len(body))}, model.ErrUnknownResult
}
