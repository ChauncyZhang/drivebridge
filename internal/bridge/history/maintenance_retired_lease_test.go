package history_test

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceKeepsRetiredEpochUntilItsReadersClose(t *testing.T) {
	ctx := context.Background()
	s, opt, entry := fixture(t)
	for _, value := range []string{"forgotten draft", "prior draft", "latest draft"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(value))
		require.NoError(t, err)
	}
	r, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	versions, err := r.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	latest := versions.Versions[0].ID
	stream, err := r.OpenBody(ctx, latest, "local")
	require.NoError(t, err)
	defer stream.Close()
	source, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: ack}}
	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	budget := history.MaintenanceBudget{MaxVersions: 2, MaxBytes: 1024}
	_, err = r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	_, err = r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	result, err := r.PublishMaintenance(ctx, job, func(context.Context) (history.RetentionPolicy, error) { return policy, nil })
	require.NoError(t, err)
	require.NotEmpty(t, result.Epoch)

	retired := filepath.Join(opt.Dir, filepath.FromSlash(job.SourceEpoch))
	_, err = r.Clean(ctx, time.Now().Add(8*24*time.Hour))
	require.NoError(t, err)
	require.DirExists(t, retired, "the grace period cannot evict an open reader's Git epoch")
	body, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.Equal(t, "latest draft", string(body))
	require.NoError(t, stream.Close())
	_, err = r.Clean(ctx, time.Now().Add(8*24*time.Hour))
	require.NoError(t, err)
	require.NoDirExists(t, retired)
	read, err := r.Read(ctx, latest, "local")
	require.NoError(t, err)
	require.Equal(t, body, read)
}
