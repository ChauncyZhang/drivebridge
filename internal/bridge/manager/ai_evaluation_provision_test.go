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
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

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
	second, err := provisionAIEvaluationBase(ctx, path, request, provider, read, idle)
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

type evaluationProvisionTestSource struct {
	t                      *testing.T
	dir, body              string
	mkdirs, uploads, reads int
	unknownFolder          bool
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
	require.Empty(s.t, token)
	require.Equal(s.t, model.AIEvaluationFileName, name)
	body, err := io.ReadAll(r)
	require.NoError(s.t, err)
	s.body = string(body)
	s.uploads++
	return larkcli.UploadResult{FileToken: "new-file", Size: int64(len(body))}, model.ErrUnknownResult
}
