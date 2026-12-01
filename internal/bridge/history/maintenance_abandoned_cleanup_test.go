package history_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/stretchr/testify/require"
)

func TestReclaimAbandonedMaintenanceKeepsOriginalAndOtherEpochs(t *testing.T) {
	for _, mode := range []string{"owned", "corrupt certificate", "still current", "interrupted after isolation", "interrupted during removal"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, opts, entry := fixture(t)
			for _, body := range []string{"first", "second", "third", "fourth"} {
				_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
				require.NoError(t, err)
			}
			r, err := history.Open(ctx, opts)
			require.NoError(t, err)
			_, err = r.Ingest(ctx, s)
			require.NoError(t, err)
			oldVersions, err := r.List(ctx, history.Query{Kind: "local_saved"})
			require.NoError(t, err)
			source, ack, err := s.HistoryCursor(ctx)
			require.NoError(t, err)
			policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1, Acknowledged: map[string]uint64{source: ack}}
			old, err := r.StartMaintenance(ctx, policy)
			require.NoError(t, err)
			_, err = r.StepMaintenance(ctx, old, history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 1 << 20})
			require.NoError(t, err)
			candidate := filepath.Join(opts.Dir, "epochs", old.ID)
			cert := filepath.Join(candidate, "abandoned-job.json")
			current := filepath.Join(opts.Dir, "compact-job.json")
			if mode == "still current" {
				raw, err := os.ReadFile(current)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(cert, raw, 0600))
			} else {
				policy.MinimumVersions = 2
				latest, err := r.StartMaintenance(ctx, policy)
				require.NoError(t, err)
				require.NotEqual(t, old.ID, latest.ID)
				require.DirExists(t, filepath.Join(opts.Dir, filepath.FromSlash(latest.CandidateEpoch)))
			}
			if mode == "corrupt certificate" {
				raw, err := os.ReadFile(cert)
				require.NoError(t, err)
				broken := bytes.Replace(raw, []byte(`"plan_sha256":"`), []byte(`"plan_sha256":"a`), 1)
				require.NotEqual(t, raw, broken)
				require.NoError(t, os.WriteFile(cert, broken, 0600))
			}
			if strings.HasPrefix(mode, "interrupted") {
				raw, err := os.ReadFile(cert)
				require.NoError(t, err)
				digest := sha256.Sum256(raw)
				started := mode == "interrupted during removal"
				journal, err := json.Marshal(map[string]any{
					"schema": 1, "id": old.ID, "profile": opts.ProfileID, "identity": opts.IdentityHash,
					"certificate_sha256": hex.EncodeToString(digest[:]), "isolated": started,
				})
				require.NoError(t, err)
				name := filepath.Join(opts.Dir, "abandoned-maintenance-job.json")
				require.NoError(t, os.WriteFile(name, journal, 0600))
				isolated := filepath.Join(opts.Dir, "abandoned-candidates", old.ID)
				require.NoError(t, os.MkdirAll(filepath.Dir(isolated), 0700))
				require.NoError(t, os.Rename(candidate, isolated))
				if started {
					require.NoError(t, os.Remove(filepath.Join(isolated, "abandoned-job.json")))
				}
			}
			innocent := filepath.Join(opts.Dir, "epochs", "12345678-4444-4242-8888-123456789abc", "manual-backup.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(innocent), 0700))
			require.NoError(t, os.WriteFile(innocent, []byte("do not touch"), 0600))
			catalogue := filepath.Join(opts.Dir, "active.json")
			before, err := os.ReadFile(catalogue)
			require.NoError(t, err)
			reopen, err := history.Open(ctx, opts)
			require.NoError(t, err)
			removed, err := reopen.ReclaimAbandonedMaintenance(ctx)
			switch mode {
			case "owned", "interrupted after isolation", "interrupted during removal":
				require.NoError(t, err)
				require.Equal(t, 1, removed)
				require.NoDirExists(t, candidate)
				require.NoDirExists(t, filepath.Join(opts.Dir, "abandoned-candidates", old.ID))
				require.NoFileExists(t, filepath.Join(opts.Dir, "abandoned-maintenance-job.json"))
				again, err := reopen.ReclaimAbandonedMaintenance(ctx)
				require.NoError(t, err)
				require.Zero(t, again)
			case "corrupt certificate":
				require.ErrorIs(t, err, history.ErrIntegrity)
				require.Zero(t, removed)
				require.DirExists(t, candidate)
			default:
				require.NoError(t, err)
				require.Zero(t, removed)
				require.DirExists(t, candidate)
			}
			after, err := os.ReadFile(catalogue)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.FileExists(t, innocent)
			got, err := reopen.Read(ctx, oldVersions.Versions[3].ID, "local")
			require.NoError(t, err)
			require.Equal(t, "first", string(got))
		})
	}
}
