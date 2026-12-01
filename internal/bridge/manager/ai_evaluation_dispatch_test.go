package manager

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationProviderYieldsToForegroundSaveAtLaunch(t *testing.T) {
	for _, operation := range []string{"create_folder", "upload_base", "edit_remote"} {
		t.Run(operation, func(t *testing.T) {
			ctx := t.Context()
			m, owner, stored := snapshotFixture(t)
			spec, err := m.spec(ctx, owner.Scope.MountID)
			require.NoError(t, err)
			worker := &worker{manager: m, spec: spec, ready: true, services: &workerServices{store: stored, runtime: &fakeRuntime{}}}
			foreground, err := stored.ObserveEntry(ctx, store.Observation{Remote: "foreground.bin", Kind: model.KindFile, Token: "foreground-object"})
			require.NoError(t, err)
			coordinated := 0
			var foregroundJob model.Job
			const foregroundBody = "foreground-save"
			runner, err := larkcli.NewManaged(larkcli.ManagedOptions{
				Executable: filepath.Join(t.TempDir(), "unexpected-provider-launch.exe"), AuthRef: "fixture", AuthRoot: t.TempDir(),
				Identity: larkcli.Identity{Brand: "feishu", AppID: "controlled", UserOpenID: "controlled"},
				Coordinator: evaluationLaunchTestCoordinator(func(ctx context.Context) error {
					coordinated++
					_, job, err := stored.Stage(ctx, foreground.ID, nil, strings.NewReader(foregroundBody))
					foregroundJob = job
					return err
				}),
			})
			require.NoError(t, err)
			client, err := cloud.New(runner, cloud.Options{TempDir: t.TempDir()})
			require.NoError(t, err)

			request := evaluationProvisionIPCRequest{Run: AIEvaluationFilePreparation{ExecutionID: uuid.NewString()}, Base: "original fixture base\n"}
			dir, err := model.AIEvaluationDirectory(request.Run.ExecutionID)
			require.NoError(t, err)
			baseHash := digestEvaluationBytes([]byte(request.Base))
			path := filepath.Join(owner.Root, "eval-launch-fixture.json")
			fixture := &evaluationProvisionTestSource{t: t, dir: dir}
			source := evaluationLaunchTestSource{evaluationProvisionTestSource: fixture, client: client, operation: operation}
			observe := func(_ context.Context, _, _, _, expected string) (model.FileIdentity, error) {
				require.Equal(t, digestEvaluationBytes([]byte(fixture.body)), expected)
				fixture.reads++
				now := time.Now().UTC()
				return model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(), SHA256: expected,
					StartedAt: now, CompletedAt: now}, nil
			}
			var run func(evaluationProvisionSource) (string, error)
			if operation == "edit_remote" {
				prepared, err := provisionAIEvaluationBase(ctx, path, request, fixture, observe, worker.evaluationUploadIdle)
				require.NoError(t, err)
				require.NotNil(t, prepared.Proof)
				mountedRead, err := observe(ctx, request.Run.ExecutionID, "new-folder", "new-file", baseHash)
				require.NoError(t, err)
				in := evaluationRemoteEditIPCRequest{Provision: request, Remote: "new fixture content\n", CanDispatch: true,
					Mounted: model.AIEvaluationFileBaseline{EntryID: model.EntryID(uuid.NewString()), Generation: 1, SnapshotID: model.SnapshotID(uuid.NewString()),
						BaseSHA256: baseHash, File: mountedRead, ObjectSHA256: prepared.Proof.ObjectSHA256, ParentSHA256: prepared.Proof.ParentSHA256}}
				run = func(source evaluationProvisionSource) (string, error) {
					result, err := stageAIEvaluationRemote(ctx, path, in, source, observe, worker.evaluationUploadIdle)
					return result.State, err
				}
			} else {
				run = func(source evaluationProvisionSource) (string, error) {
					result, err := provisionAIEvaluationBase(ctx, path, request, source, observe, worker.evaluationUploadIdle)
					return result.State, err
				}
			}
			state, err := run(source)
			require.NoError(t, err)
			require.Equal(t, "waiting_upload_queue", state)
			require.Equal(t, 1, coordinated)
			after, err := worker.status(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, after.Queued)
			journal, err := loadEvaluationProviderJournal(path)
			require.NoError(t, err)
			require.Equal(t, operation != "create_folder", journal.FolderSent)
			require.Equal(t, operation == "edit_remote", journal.UploadSent)
			require.Nil(t, journal.Remote, "known pre-dispatch refusal must not leave an unknown outcome")
			require.Zero(t, fixture.remoteUploads)

			_, _, err = stored.Prepare(ctx, foregroundJob.ID)
			require.NoError(t, err)
			now := time.Now().UTC()
			publication, err := stored.Confirm(ctx, foregroundJob.ID, model.Snapshot{
				Token: foreground.Token, FileData: foregroundJob.Local, Size: int64(len(foregroundBody)),
				FileIdentity: &model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(),
					SHA256: digestEvaluationBytes([]byte(foregroundBody)), StartedAt: now, CompletedAt: now},
			})
			require.NoError(t, err)
			_, err = stored.CommitPublication(ctx, publication)
			require.NoError(t, err)
			idle, err := worker.evaluationUploadIdle(ctx)
			require.NoError(t, err)
			require.True(t, idle, "the foreground save must finish before evaluation")
			for range 2 {
				state, err := run(fixture)
				require.NoError(t, err)
				if operation == "edit_remote" {
					require.Equal(t, "fixture_remote_staged", state)
					require.Equal(t, 1, fixture.remoteUploads)
				} else {
					require.Equal(t, "awaiting_fixture_base_mount", state)
				}
			}
			require.Equal(t, 1, fixture.mkdirs)
			require.Equal(t, 1, fixture.uploads)
		})
	}
}

type evaluationLaunchTestCoordinator func(context.Context) error

func (c evaluationLaunchTestCoordinator) WithCredentialLocks(ctx context.Context, _, _ string, next func() error) error {
	if err := c(ctx); err != nil {
		return err
	}
	return next()
}

func (c evaluationLaunchTestCoordinator) WithEnrollmentLock(_ context.Context, next func() error) error {
	return next()
}

type evaluationLaunchTestSource struct {
	*evaluationProvisionTestSource
	client    *cloud.Client
	operation string
}

func (s evaluationLaunchTestSource) CreateFolder(ctx context.Context, parent, name string) (string, error) {
	if s.operation == "create_folder" {
		return s.client.CreateFolder(ctx, parent, name)
	}
	return s.evaluationProvisionTestSource.CreateFolder(ctx, parent, name)
}

func (s evaluationLaunchTestSource) UploadFile(ctx context.Context, parent, token, name string, body io.Reader) (larkcli.UploadResult, error) {
	return s.client.UploadFile(ctx, parent, token, name, body)
}
