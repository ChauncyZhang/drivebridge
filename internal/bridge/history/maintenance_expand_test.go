package history_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceAddsLateProtectionAndReusesVerifiedContent(t *testing.T) {
	for _, mode := range []string{"resume_before_rewind", "resume_after_rewind", "source_watermarks_advanced"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, opt, entry := fixture(t)
			big := strings.Repeat("body already verified in candidate\n", 4500)
			for _, body := range []string{"retained prefix", "newly protected", "eligible to expire", big} {
				_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
				require.NoError(t, err)
			}
			r, err := history.Open(ctx, opt)
			require.NoError(t, err)
			_, err = r.Ingest(ctx, s)
			require.NoError(t, err)
			page, err := r.List(ctx, history.Query{Kind: "local_saved"})
			require.NoError(t, err)
			require.Len(t, page.Versions, 4)
			require.NoError(t, r.Pin(ctx, page.Versions[3].ID, true))
			source, ack, err := s.HistoryCursor(ctx)
			require.NoError(t, err)
			policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
				Acknowledged: map[string]uint64{source: ack}}
			job, err := r.StartMaintenance(ctx, policy)
			require.NoError(t, err)
			budget := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 32 << 10}
			first, err := r.StepMaintenance(ctx, job, budget)
			require.NoError(t, err)
			require.Equal(t, 1, first.CompletedVersions)
			current := first
			for batch := 0; current.Phase != "ready_to_verify" && batch < 12; batch++ {
				current, err = r.StepMaintenance(ctx, job, budget)
				require.NoError(t, err)
			}
			require.Equal(t, "ready_to_verify", current.Phase)
			require.Equal(t, 2, current.CompletedVersions)
			expectCount := 3
			expectPrefix := 1
			expectHead := first.CandidateHead
			if mode == "source_watermarks_advanced" {
				_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("new source tail"))
				require.NoError(t, err)
				_, err = r.Ingest(ctx, s)
				require.NoError(t, err)
				for i := 0; i < 2; i++ {
					current, err = r.StepMaintenance(ctx, job, budget)
					require.NoError(t, err)
				}
				require.Equal(t, "ready_to_verify", current.Phase)
				require.Equal(t, 1, current.TailVersions)
				expectCount = 4
				expectPrefix = 0
				expectHead = ""
			}
			require.NoError(t, r.Pin(ctx, page.Versions[2].ID, true))
			catalogue := filepath.Join(opt.Dir, "active.json")
			before, err := os.ReadFile(catalogue)
			require.NoError(t, err)
			snapshot := func(context.Context) (history.RetentionPolicy, error) { return policy, nil }
			result, publishErr := r.PublishMaintenance(ctx, job, snapshot)
			require.ErrorIs(t, publishErr, history.ErrMaintenanceChanged)
			require.Empty(t, result.Epoch)
			expanded, changed, err := r.ExpandMaintenance(ctx, publishErr)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, "copying", expanded.Phase)
			require.Equal(t, job.ID, expanded.ID)
			require.Equal(t, job.CandidateEpoch, expanded.CandidateEpoch)
			require.Equal(t, expectCount, expanded.PlannedVersions)
			require.Equal(t, expectPrefix, expanded.CompletedVersions)
			require.Equal(t, expectHead, expanded.CandidateHead)
			after, err := os.ReadFile(catalogue)
			require.NoError(t, err)
			require.Equal(t, before, after)
			binary := opt.GitExecutable
			if binary == "" {
				binary, err = exec.LookPath("git")
				require.NoError(t, err)
			}
			candidate := filepath.Join(opt.Dir, filepath.FromSlash(job.CandidateEpoch))
			if mode == "resume_after_rewind" {
				command := exec.CommandContext(ctx, binary, "--git-dir="+candidate, "update-ref",
					"refs/heads/history", expanded.CandidateHead, current.CandidateHead)
				out, err := command.CombinedOutput()
				require.NoError(t, err, "%s", out)
			}
			gate := t.TempDir()
			wrapper, err := os.Executable()
			require.NoError(t, err)
			t.Setenv(maintenanceBlockGit, binary)
			t.Setenv(maintenanceBlockDir, gate)
			t.Setenv(maintenanceBlockOID, page.Versions[0].Bodies["local"].OID)
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			wrapped := opt
			wrapped.GitExecutable = wrapper
			reopened, err := history.Open(ctx, wrapped)
			require.NoError(t, err)
			found, err := reopened.ResumeMaintenance(ctx, policy)
			require.NoError(t, err)
			require.Equal(t, expanded, found)
			_, err = reopened.StepMaintenance(ctx, job, budget)
			require.ErrorIs(t, err, history.ErrMaintenanceChanged, "stale revision cannot mutate the candidate")
			limited, stop := context.WithTimeout(ctx, 12*time.Second)
			defer stop()
			current = found
			for batch := 0; current.Phase != "ready_to_verify" && batch < 8; batch++ {
				current, err = reopened.StepMaintenance(limited, expanded, budget)
				require.NoError(t, err)
				require.Zero(t, current.CopiedBytesInVersion, "previous verified blob must fit even below its original media size")
			}
			require.Equal(t, "ready_to_verify", current.Phase)
			require.NoFileExists(t, filepath.Join(gate, "entered"))
			result, err = r.PublishMaintenance(ctx, expanded, snapshot)
			require.NoError(t, err)
			require.Equal(t, job.CandidateEpoch, result.Epoch)
			for id, expected := range map[string]string{page.Versions[0].ID: big, page.Versions[2].ID: "newly protected", page.Versions[3].ID: "retained prefix"} {
				got, err := r.Read(ctx, id, "local")
				require.NoError(t, err)
				require.Equal(t, expected, string(got))
			}
			_, err = r.Read(ctx, page.Versions[1].ID, "local")
			require.ErrorIs(t, err, history.ErrBodyUnavailable)
			if mode == "source_watermarks_advanced" {
				page, err := r.List(ctx, history.Query{Kind: "local_saved", Limit: 1})
				require.NoError(t, err)
				require.Len(t, page.Versions, 1)
				got, err := r.Read(ctx, page.Versions[0].ID, "local")
				require.NoError(t, err)
				require.Equal(t, "new source tail", string(got))
			}
		})
	}
}
