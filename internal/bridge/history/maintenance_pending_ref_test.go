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

func TestMaintenancePendingRefNeedsExactOriginalVersion(t *testing.T) {
	for _, mode := range []string{"recognized_after_ref_update", "wrong_event_same_parent"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, opt, entry := fixture(t)
			for _, body := range []string{"one", "two", "three", "four"} {
				_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
				require.NoError(t, err)
			}
			r, err := history.Open(ctx, opt)
			require.NoError(t, err)
			_, err = r.Ingest(ctx, s)
			require.NoError(t, err)
			versions, err := r.List(ctx, history.Query{Kind: "local_saved"})
			require.NoError(t, err)
			require.NoError(t, r.Pin(ctx, versions.Versions[3].ID, true))
			id, ack, err := s.HistoryCursor(ctx)
			require.NoError(t, err)
			policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
				Acknowledged: map[string]uint64{id: ack}}
			job, err := r.StartMaintenance(ctx, policy)
			require.NoError(t, err)
			step := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 1 << 20}
			first, err := r.StepMaintenance(ctx, job, step)
			require.NoError(t, err)
			require.Equal(t, 1, first.CompletedVersions)

			path := filepath.Join(opt.Dir, "compact-job.json")
			firstState, err := os.ReadFile(path)
			require.NoError(t, err)
			var pending string
			if mode == "recognized_after_ref_update" {
				second, err := r.StepMaintenance(ctx, job, step)
				require.NoError(t, err)
				require.Equal(t, 2, second.CompletedVersions)
				pending = second.CandidateHead
			} else {
				binary := opt.GitExecutable
				if binary == "" {
					binary, err = exec.LookPath("git")
					require.NoError(t, err)
				}
				git := func(args ...string) string {
					t.Helper()
					candidate := filepath.Join(opt.Dir, filepath.FromSlash(first.CandidateEpoch))
					prefix := []string{"--git-dir=" + candidate, "-c", "user.name=Test", "-c", "user.email=test@example.invalid"}
					raw, err := exec.CommandContext(ctx, binary, append(prefix, args...)...).CombinedOutput()
					require.NoError(t, err, "%s", raw)
					return strings.TrimSpace(string(raw))
				}
				tree := git("rev-parse", first.CandidateHead+"^{tree}")
				pending = git("commit-tree", tree, "-p", first.CandidateHead, "-m", "same parent, wrong original event")
			}

			var afterPlan map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(firstState, &afterPlan))
			rawPending, err := json.Marshal(pending)
			require.NoError(t, err)
			afterPlan["pending_head"] = rawPending
			raw, err := json.Marshal(afterPlan)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0600))
			reopened, err := history.Open(ctx, opt)
			require.NoError(t, err)
			resumed, err := reopened.StepMaintenance(ctx, job, step)
			if mode == "wrong_event_same_parent" {
				require.ErrorIs(t, err, history.ErrIntegrity)
				require.Equal(t, first.CompletedVersions, resumed.CompletedVersions)
				actual, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, raw, actual)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, resumed.CompletedVersions)
			require.Equal(t, pending, resumed.CandidateHead)
		})
	}
}
