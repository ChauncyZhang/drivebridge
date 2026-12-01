package history_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceReclaimsOnlyFreshlyAuthorizedRetiredEpochs(t *testing.T) {
	for _, mode := range []string{"late_reference", "reader_open", "interrupted_after_isolation", "restart_before_private_rename", "snapshot_unavailable", "active_copy_corrupt"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, opt, entry := fixture(t)
			for _, value := range []string{"older original body", "current original body"} {
				_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(value))
				require.NoError(t, err)
			}
			r, err := history.Open(ctx, opt)
			require.NoError(t, err)
			_, err = r.Ingest(ctx, s)
			require.NoError(t, err)
			versions, err := r.List(ctx, history.Query{Kind: "local_saved"})
			require.NoError(t, err)
			require.Len(t, versions.Versions, 2)
			latest, oldest := versions.Versions[0].ID, versions.Versions[1].ID
			var reader io.ReadCloser
			if mode == "reader_open" {
				reader, err = r.OpenBody(ctx, latest, "local")
				require.NoError(t, err)
				defer reader.Close()
			}
			source, ack, err := s.HistoryCursor(ctx)
			require.NoError(t, err)
			policy := history.RetentionPolicy{Now: time.Now().Add(65 * 24 * time.Hour), MinimumVersions: 1,
				Acknowledged: map[string]uint64{source: ack}}
			job, err := r.StartMaintenance(ctx, policy)
			require.NoError(t, err)
			budget := history.MaintenanceBudget{MaxVersions: 4, MaxBytes: 1024}
			_, err = r.StepMaintenance(ctx, job, budget)
			require.NoError(t, err)
			_, err = r.StepMaintenance(ctx, job, budget)
			require.NoError(t, err)
			compacted, err := r.PublishMaintenance(ctx, job, func(context.Context) (history.RetentionPolicy, error) { return policy, nil })
			require.NoError(t, err)
			require.Equal(t, job.CandidateEpoch, compacted.Epoch)
			retired := filepath.Join(opt.Dir, filepath.FromSlash(job.SourceEpoch))
			now := time.Now().Add(8 * 24 * time.Hour)
			unavailable := errors.New("original worker proof unavailable")
			snapshot := func(context.Context) (history.RetentionPolicy, func(), error) { return policy, nil, nil }
			unreachable := func(context.Context) (history.RetentionPolicy, func(), error) {
				return history.RetentionPolicy{}, nil, unavailable
			}
			switch mode {
			case "late_reference":
				changed := func(context.Context) (history.RetentionPolicy, func(), error) {
					expanded := policy
					expanded.Protected = map[string]bool{oldest: true}
					return expanded, nil, nil
				}
				removed, err := r.ReclaimRetiredHistory(ctx, now, changed)
				require.NoError(t, err)
				require.Zero(t, removed)
				require.DirExists(t, retired)
			case "reader_open":
				removed, err := r.ReclaimRetiredHistory(ctx, now, snapshot)
				require.NoError(t, err)
				require.Zero(t, removed)
				require.DirExists(t, retired)
				body, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.Equal(t, "current original body", string(body))
				require.NoError(t, reader.Close())
			case "snapshot_unavailable":
				removed, err := r.ReclaimRetiredHistory(ctx, now, unreachable)
				require.ErrorIs(t, err, unavailable)
				require.Zero(t, removed)
				require.DirExists(t, retired)
			case "active_copy_corrupt":
				ref := versions.Versions[0].Bodies["local"]
				object := filepath.Join(opt.Dir, filepath.FromSlash(compacted.Epoch), "objects", ref.OID[:2], ref.OID[2:])
				before, err := os.ReadFile(object)
				require.NoError(t, err)
				require.NoError(t, os.Chmod(object, 0600))
				require.NoError(t, os.WriteFile(object, []byte("damaged current Git copy"), 0600))
				removed, err := r.ReclaimRetiredHistory(ctx, now, snapshot)
				require.ErrorIs(t, err, history.ErrIntegrity)
				require.Zero(t, removed)
				require.DirExists(t, retired)
				require.NoError(t, os.WriteFile(object, before, 0600))
			case "interrupted_after_isolation", "restart_before_private_rename":
				attempt, interrupt := context.WithCancel(ctx)
				defer interrupt()
				removed, err := r.ReclaimRetiredHistory(attempt, now, func(owned context.Context) (history.RetentionPolicy, func(), error) {
					blocked, cancel := context.WithTimeout(platform.WithoutHistoryProtection(owned), 60*time.Millisecond)
					defer cancel()
					release, err := platform.AcquireHistoryProtectionAt(blocked, opt.ProtectionDomain, opt.IdentityHash, true)
					if release != nil {
						release()
					}
					require.Error(t, err, "retirement must capture fresh protection under the account gate")
					return policy, interrupt, nil
				})
				require.ErrorIs(t, err, context.Canceled)
				require.Zero(t, removed)
				require.NoDirExists(t, retired, "only the verified private quarantine remains")
				work, err := os.ReadDir(filepath.Join(opt.Dir, "retirements"))
				require.NoError(t, err)
				require.Len(t, work, 1)
				private := filepath.Join(opt.Dir, "retirements", work[0].Name())
				orphanGit := filepath.Join(private, "history.git")
				require.DirExists(t, orphanGit)
				expectedBeforeResume := orphanGit
				if mode == "restart_before_private_rename" {
					// Reconstruct the original transaction boundary after the
					// catalogue update and before either filesystem rename.
					require.NoError(t, os.Rename(orphanGit, retired))
					require.NoError(t, os.Rename(filepath.Join(private, "index.db"), filepath.Join(filepath.Dir(retired), "index.db")))
					filename := filepath.Join(opt.Dir, "retire-job.json")
					raw, err := os.ReadFile(filename)
					require.NoError(t, err)
					var record map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(raw, &record))
					delete(record, "isolated")
					saved, err := json.Marshal(record)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filename, saved, 0600))
					expectedBeforeResume = retired
				}
				r, err = history.Open(ctx, opt)
				require.NoError(t, err)
				removed, err = r.ReclaimRetiredHistory(ctx, now, unreachable)
				require.ErrorIs(t, err, unavailable)
				require.Zero(t, removed)
				require.DirExists(t, expectedBeforeResume)
			}

			removed, err := r.ReclaimRetiredHistory(ctx, now, snapshot)
			require.NoError(t, err)
			require.Equal(t, 1, removed)
			require.NoDirExists(t, retired)
			body, err := r.Read(ctx, latest, "local")
			require.NoError(t, err)
			require.Equal(t, "current original body", string(body))
			removed, err = r.ReclaimRetiredHistory(ctx, now, snapshot)
			require.NoError(t, err)
			require.Zero(t, removed)
		})
	}
}

func TestMaintenanceReclaimPreservesRealUpgradeBackup(t *testing.T) {
	ctx := context.Background()
	s, opt, entry := fixture(t)
	for _, value := range []string{"legacy body to keep in upgrade backup", "current original body"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(value))
		require.NoError(t, err)
	}
	r, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	versions, err := r.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, versions.Versions, 2)
	// The same genuine Git objects now predate the catalogue upgrade.
	for _, file := range []string{"active.json", "catalogue-v1-backup.json"} {
		require.NoError(t, os.Remove(filepath.Join(opt.Dir, file)))
	}
	r, err = history.Open(ctx, opt)
	require.NoError(t, err)
	source, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(65 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: ack}}
	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	budget := history.MaintenanceBudget{MaxVersions: 4, MaxBytes: 1024}
	_, err = r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	_, err = r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	result, err := r.PublishMaintenance(ctx, job, func(context.Context) (history.RetentionPolicy, error) { return policy, nil })
	require.NoError(t, err)
	require.NotEmpty(t, result.Epoch)
	removed, err := r.ReclaimRetiredHistory(ctx, time.Now().Add(8*24*time.Hour), func(context.Context) (history.RetentionPolicy, func(), error) {
		t.Fatal("upgrade backup must not become a retirement candidate")
		return policy, nil, nil
	})
	require.NoError(t, err)
	require.Zero(t, removed)
	require.FileExists(t, filepath.Join(opt.Dir, "catalogue-v1-backup.json"))
	binary := opt.GitExecutable
	if binary == "" {
		binary, err = exec.LookPath("git")
		require.NoError(t, err)
	}
	git := filepath.Join(opt.Dir, filepath.FromSlash(job.SourceEpoch))
	command := exec.CommandContext(ctx, binary, "--git-dir="+git, "cat-file", "blob", versions.Versions[1].Bodies["local"].OID)
	body, err := command.CombinedOutput()
	require.NoError(t, err, "%s", body)
	require.Equal(t, "legacy body to keep in upgrade backup", string(body))
}
