package history_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestMaintenancePublicationUsesLatestProtectedFacts(t *testing.T) {
	for _, mode := range []string{"publish", "new_pin", "new_lease", "new_worker_reference", "unavailable_worker", "new_source_tip", "changed_policy", "corrupt_candidate"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, opt, entry := fixture(t)
			for _, body := range []string{"old unretained", "older retained", "newest retained"} {
				_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(body))
				require.NoError(t, err)
			}
			r, err := history.Open(ctx, opt)
			require.NoError(t, err)
			_, err = r.Ingest(ctx, s)
			require.NoError(t, err)
			page, err := r.List(ctx, history.Query{Kind: "local_saved"})
			require.NoError(t, err)
			require.Len(t, page.Versions, 3)
			initial, err := r.List(ctx, history.Query{})
			require.NoError(t, err)
			oldest, middle, newest := page.Versions[2], page.Versions[1], page.Versions[0]
			require.NoError(t, r.Pin(ctx, middle.ID, true))
			source, ack, err := s.HistoryCursor(ctx)
			require.NoError(t, err)
			policy := history.RetentionPolicy{Now: time.Now().UTC().Add(60 * 24 * time.Hour), MinimumVersions: 1,
				Acknowledged: map[string]uint64{source: ack}}
			job, err := r.StartMaintenance(ctx, policy)
			require.NoError(t, err)
			require.Equal(t, 2, job.PlannedVersions)
			budget := history.MaintenanceBudget{MaxVersions: 8, MaxBytes: 1024}
			_, err = r.StepMaintenance(ctx, job, budget)
			require.NoError(t, err)
			ready, err := r.StepMaintenance(ctx, job, budget)
			require.NoError(t, err)
			require.Equal(t, "ready_to_verify", ready.Phase)
			catalogue := filepath.Join(opt.Dir, "active.json")
			previous, err := os.ReadFile(catalogue)
			require.NoError(t, err)
			want := history.ErrMaintenanceChanged
			var existingReader io.ReadCloser
			switch mode {
			case "publish":
				existingReader, err = r.OpenBody(ctx, middle.ID, "local")
				require.NoError(t, err)
				defer existingReader.Close()
			case "new_pin":
				require.NoError(t, r.Pin(ctx, oldest.ID, true))
			case "new_lease":
				existingReader, err = r.OpenBody(ctx, oldest.ID, "local")
				require.NoError(t, err)
				defer existingReader.Close()
			case "new_source_tip":
				_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("after candidate became ready"))
				require.NoError(t, err)
				_, err = r.Ingest(ctx, s)
				require.NoError(t, err)
			case "corrupt_candidate":
				ref := newest.Bodies["local"]
				gitDir := filepath.Join(opt.Dir, filepath.FromSlash(job.CandidateEpoch))
				object := filepath.Join(gitDir, "objects", ref.OID[:2], ref.OID[2:])
				require.NoError(t, os.Chmod(object, 0600))
				require.NoError(t, os.WriteFile(object, []byte("not a Git object"), 0600))
				want = history.ErrIntegrity
			}
			noSnapshot := errors.New("authenticated worker is unavailable")
			calls := 0
			var pendingPin chan error
			snapshot := func(ctx context.Context) (history.RetentionPolicy, error) {
				calls++
				if mode == "publish" {
					blocked, cancel := context.WithTimeout(platform.WithoutHistoryProtection(ctx), 80*time.Millisecond)
					defer cancel()
					release, err := platform.AcquireHistoryProtectionAt(blocked, opt.ProtectionDomain, opt.IdentityHash, true)
					if release != nil {
						release()
					}
					require.Error(t, err, "protection callback must run under actual exclusive process ownership")
					pendingPin = make(chan error, 1)
					entered := make(chan struct{})
					go func(detached context.Context) {
						close(entered)
						pendingPin <- r.Pin(detached, oldest.ID, true)
					}(platform.WithoutHistoryProtection(ctx))
					<-entered
					select {
					case err := <-pendingPin:
						t.Fatalf("pin completed during exclusive publication: %v", err)
					case <-time.After(60 * time.Millisecond):
					}
				}
				fresh := policy
				if mode == "new_worker_reference" {
					fresh.Protected = map[string]bool{oldest.ID: true}
				}
				if mode == "changed_policy" {
					fresh.MinimumVersions++
				}
				if mode == "unavailable_worker" {
					return history.RetentionPolicy{}, noSnapshot
				}
				return fresh, nil
			}
			if mode == "unavailable_worker" {
				want = noSnapshot
			}
			result, err := r.PublishMaintenance(ctx, job, snapshot)
			if mode != "publish" {
				require.ErrorIs(t, err, want)
				require.Empty(t, result.Epoch)
				actual, err := os.ReadFile(catalogue)
				require.NoError(t, err)
				require.Equal(t, previous, actual)
				body, err := r.Read(ctx, oldest.ID, "local")
				require.NoError(t, err)
				require.Equal(t, "old unretained", string(body))
				if mode == "corrupt_candidate" || mode == "new_source_tip" {
					require.Zero(t, calls)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, history.CompactResult{Retained: 2, Expired: len(initial.Versions) - 2, Epoch: job.CandidateEpoch}, result)
			require.Equal(t, 1, calls)
			select {
			case err := <-pendingPin:
				require.ErrorIs(t, err, history.ErrBodyUnavailable, "late protection revalidates the active epoch")
			case <-time.After(5 * time.Second):
				t.Fatal("queued pin did not resume")
			}
			require.DirExists(t, filepath.Join(opt.Dir, filepath.FromSlash(job.SourceEpoch)))
			read, err := io.ReadAll(existingReader)
			require.NoError(t, err)
			require.Equal(t, "older retained", string(read))
			published, err := history.Open(ctx, opt)
			require.NoError(t, err)
			read, err = published.Read(ctx, newest.ID, "local")
			require.NoError(t, err)
			require.Equal(t, "newest retained", string(read))
			_, err = published.Read(ctx, oldest.ID, "local")
			require.ErrorIs(t, err, history.ErrBodyUnavailable)
			again, err := published.PublishMaintenance(ctx, job, snapshot)
			require.NoError(t, err)
			require.Equal(t, result, again)
			require.Equal(t, 1, calls, "restart confirms the original completed publication")
			next, err := published.StartMaintenance(ctx, policy)
			require.NoError(t, err)
			require.Equal(t, "unchanged", next.Phase)
		})
	}
}
