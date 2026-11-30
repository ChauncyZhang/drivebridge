package history_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceResumesTailWhileSourceKeepsArchiving(t *testing.T) {
	ctx := context.Background()
	s, opt, entry := fixture(t)
	for _, body := range []string{"expired original", "retained at plan time"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
		require.NoError(t, err)
	}
	r, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	source, acknowledged, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: acknowledged}}
	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	budget := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 32 << 10}
	initial, err := r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, "catching_up", initial.Phase)
	archive := func(text string) history.Version {
		t.Helper()
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(text))
		require.NoError(t, err)
		result, err := r.Ingest(ctx, s)
		require.NoError(t, err)
		require.Positive(t, result.Archived)
		page, err := r.List(ctx, history.Query{Kind: "local_saved", Limit: 1})
		require.NoError(t, err)
		return page.Versions[0]
	}
	big := archive(strings.Repeat("first tail payload\n", 3900))
	small := archive("second tail payload")
	first, err := r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, initial.CandidateHead, first.CandidateHead)
	require.Equal(t, budget.MaxBytes, first.CopiedBytesInVersion)
	later := archive("later tail payload")
	reopened, err := history.Open(ctx, opt)
	require.NoError(t, err)
	checkpoint := filepath.Join(opt.Dir, "compact-job.json")
	good, err := os.ReadFile(checkpoint)
	require.NoError(t, err)
	fields := map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal(good, &fields))
	fields["tail_pending"], err = json.Marshal(small.Commit)
	require.NoError(t, err)
	foreign, err := json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(checkpoint, foreign, 0600))
	refused, err := reopened.StepMaintenance(ctx, job, budget)
	require.ErrorIs(t, err, history.ErrIntegrity, "a later commit is not the saved in-progress tail")
	require.Equal(t, first, refused)
	preserved, err := os.ReadFile(checkpoint)
	require.NoError(t, err)
	require.Equal(t, foreign, preserved)
	require.NoError(t, os.WriteFile(checkpoint, good, 0600))
	recovered, err := reopened.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, first, recovered)
	second, err := reopened.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, initial.CandidateHead, second.CandidateHead)
	require.Equal(t, 2*budget.MaxBytes, second.CopiedBytesInVersion)

	binary := opt.GitExecutable
	if binary == "" {
		binary, err = exec.LookPath("git")
		require.NoError(t, err)
	}
	candidate := filepath.Join(opt.Dir, filepath.FromSlash(job.CandidateEpoch))
	assertHead := func(job history.MaintenanceJob, want history.Version) {
		t.Helper()
		require.Zero(t, job.CopiedBytesInVersion)
		require.NotEqual(t, initial.CandidateHead, job.CandidateHead)
		command := exec.CommandContext(ctx, binary, "--git-dir="+candidate, "cat-file", "blob", job.CandidateHead+":last-event.json")
		body, err := command.Output()
		require.NoError(t, err)
		var actual history.Version
		require.NoError(t, json.Unmarshal(body, &actual))
		require.Equal(t, want.ID, actual.ID)
		require.Equal(t, want.Bodies, actual.Bodies)
	}
	for i, version := range []history.Version{big, small, later} {
		progress, err := reopened.StepMaintenance(ctx, job, budget)
		require.NoError(t, err)
		require.Equal(t, "catching_up", progress.Phase)
		require.Equal(t, i+1, progress.TailVersions)
		require.Equal(t, version.Commit, progress.TailSourceHead)
		assertHead(progress, version)
	}
	ready, err := reopened.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, "ready_to_verify", ready.Phase)
	newest := archive("arrived after readiness")
	progress, err := reopened.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, "catching_up", progress.Phase)
	require.Equal(t, 4, progress.TailVersions)
	require.Equal(t, newest.Commit, progress.TailSourceHead)
	assertHead(progress, newest)
	require.Equal(t, job.SourceHead, progress.SourceHead)
	recent, err := reopened.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, recent.Versions, 6, "readiness cannot expire any live version by itself")
}
