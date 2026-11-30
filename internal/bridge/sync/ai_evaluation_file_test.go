package syncer

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationFileRequiresFreshBytesForTheOriginalFixture(t *testing.T) {
	run := uuid.NewString()
	dir, err := model.AIEvaluationDirectory(run)
	require.NoError(t, err)
	const base = "alpha one\n\nsection two\n"
	const local = "alpha <mark>new wording</mark>\n\nsection two\n"
	const wanted = "alpha new wording\n\nsection two\n"
	remote := dir + "/" + model.AIEvaluationFileName
	s, e, cloud, entry := plainFileSetup(t, remote, base)
	defer s.Close()
	entry, err = s.ObserveEntry(bg, store.Observation{Remote: remote, CloudName: model.AIEvaluationFileName, Kind: model.KindFile, Token: entry.Token})
	require.NoError(t, err)
	folder, err := s.ObserveEntry(bg, store.Observation{Remote: dir, CloudName: dir, Kind: model.KindFolder, Token: "dedicated-parent"})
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
			Range: model.AISourceRange{SourceRef: "local", End: len(input.Body)}, BeforeSHA256: input.SHA256, Replacement: wanted,
		}},
	}})
	require.NoError(t, err)
	req := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: validation.ID, CandidateHash: validation.CandidateHash, Expected: validation.Expected}
	receipt, err := e.ApplyAIPlan(bg, req)
	require.NoError(t, err)
	readback := model.AIEvaluationFileRequest{ExecutionID: run, EntryID: entry.ID, RequestID: receipt.RequestID}
	_, err = e.ObserveAIEvaluationFile(bg, readback)
	require.ErrorIs(t, err, model.ErrUnknownResult)
	require.NoError(t, e.SyncEntry(bg, entry.ID))
	writes := cloud.writes
	one, err := e.ObserveAIEvaluationFile(bg, readback)
	require.NoError(t, err)
	two, err := e.ObserveAIEvaluationFile(bg, readback)
	require.NoError(t, err)
	require.Equal(t, receipt, one.Completed.Receipt)
	require.Equal(t, receipt.CandidateHash, one.File.SHA256)
	require.NotEqual(t, one.File.ObservationID, two.File.ObservationID, "each proof must independently download the file")
	require.Equal(t, writes, cloud.writes)
	cloud.file = []byte("wrong actual bytes despite retained F3")
	_, err = e.ObserveAIEvaluationFile(bg, readback)
	require.ErrorIs(t, err, model.ErrUnknownResult)
	cloud.file = []byte(wanted)
	cloud.items[1].Token = "a-different-object-with-the-same-name"
	_, err = e.ObserveAIEvaluationFile(bg, readback)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	readback.ExecutionID = uuid.NewString()
	_, err = e.ObserveAIEvaluationFile(bg, readback)
	require.ErrorIs(t, err, model.ErrUnsupportedContent)
	require.Equal(t, writes, cloud.writes)
}
