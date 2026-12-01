package store

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestAIEvaluationDiscoversOnlyThePreparedFailureGeneration(t *testing.T) {
	s, _, scope := openTest(t)
	execution := uuid.NewString()
	dir, err := model.AIEvaluationDirectory(execution)
	require.NoError(t, err)
	mountedDir := "个人目录/" + dir
	_, err = s.ObserveEntry(ctx, Observation{Remote: mountedDir, CloudName: dir, Token: "fixture-parent", Kind: model.KindFolder})
	require.NoError(t, err)
	entry, err := s.ObserveEntry(ctx, Observation{Remote: mountedDir + "/" + model.AIEvaluationFileName, CloudName: model.AIEvaluationFileName,
		Token: "fixture-file", Kind: model.KindFile})
	require.NoError(t, err)
	target := model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: entry.ID}
	request := model.AIEvaluationFailureRequest{ExecutionID: execution, Target: target, Generation: entry.Generation + 1, RequireConflict: true}
	got, err := s.EvaluationFailure(ctx, request)
	require.NoError(t, err)
	require.Nil(t, got)
	entry, job, err := s.Stage(ctx, entry.ID, nil, strings.NewReader("original controlled merge input"))
	require.NoError(t, err)
	_, _, err = s.Prepare(ctx, job.ID)
	require.NoError(t, err)
	require.NoError(t, s.PauseJob(ctx, job.ID, model.StatusBlocked, "test_blocked"))
	got, err = s.EvaluationFailure(ctx, request)
	require.NoError(t, err)
	require.Nil(t, got, "a merge slot must not attach the upload diagnosis before its actual conflict")
	correctSum := sha256.Sum256([]byte("original controlled merge input"))
	wrongSum := sha256.Sum256([]byte("another save at that version"))
	upload := request
	upload.RequireConflict = false
	upload.LocalSHA256 = hex.EncodeToString(wrongSum[:])
	_, err = s.EvaluationFailure(ctx, upload)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	upload.LocalSHA256 = hex.EncodeToString(correctSum[:])
	matchedUpload, err := s.EvaluationFailure(ctx, upload)
	require.NoError(t, err)
	require.Equal(t, job.ID, matchedUpload.Target.JobID)
	item := model.Conflict{ID: model.ConflictID(uuid.NewString()), EntryID: entry.ID, Generation: entry.Generation, Reason: "text_overlap",
		Base: entry.Local, Local: entry.Local, Remote: entry.Local, Draft: entry.Local}
	require.NoError(t, s.SaveConflict(ctx, item))
	got, err = s.EvaluationFailure(ctx, request)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Empty(t, got.Target.DiagnosticCycle, "ordinary conflict does not have an upload diagnostic cycle")
	require.Equal(t, item.ID, got.Target.ConflictID)
	require.Equal(t, request.Generation, got.Generation)

	request.LocalSHA256 = hex.EncodeToString(wrongSum[:])
	observed, err := s.EvaluationFailure(ctx, request)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Nil(t, observed)
	request.LocalSHA256 = hex.EncodeToString(correctSum[:])
	observed, err = s.EvaluationFailure(ctx, request)
	require.NoError(t, err)
	require.Equal(t, got, observed)

	duplicate := item
	duplicate.ID = model.ConflictID(uuid.NewString())
	require.NoError(t, s.SaveConflict(ctx, duplicate))
	_, err = s.EvaluationFailure(ctx, request)
	require.ErrorIs(t, err, model.ErrUnknownResult)
	request.Target.ConflictID = item.ID
	one, err := s.EvaluationFailure(ctx, request)
	require.NoError(t, err)
	require.Equal(t, got, one)
	require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error {
		item.Resolved = true
		return put(tx, "conflicts", string(item.ID), item)
	}))
	closed, err := s.EvaluationFailure(ctx, request)
	require.NoError(t, err)
	require.Equal(t, got.EpisodeID, closed.EpisodeID)
	require.Equal(t, got.EvidenceHash, closed.EvidenceHash)
	require.Greater(t, closed.Seq, got.Seq)

	request.ExecutionID = uuid.NewString()
	_, err = s.EvaluationFailure(ctx, request)
	require.ErrorIs(t, err, model.ErrIdentityChanged)
	request.ExecutionID = execution
	request.Target.ProfileID = model.ProfileID(uuid.NewString())
	_, err = s.EvaluationFailure(ctx, request)
	require.ErrorIs(t, err, model.ErrIdentityChanged)
	request.Target.ProfileID = scope.ProfileID
	require.NoError(t, os.WriteFile(s.blobPath(item.Local), []byte("corrupt same content address"), 0600))
	observed, err = s.EvaluationFailure(ctx, request)
	require.ErrorIs(t, err, ErrIntegrity)
	require.Nil(t, observed)
}
