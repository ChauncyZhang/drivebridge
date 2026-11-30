package history_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceBlobResumesAcrossReopen(t *testing.T) {
	for _, mode := range []string{"loose", "packed", "last_chunk_corrupt", "earlier_chunk_corrupt"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, opt, entry := fixture(t)
			const chunk = 64 << 10
			payload := make([]byte, 5*chunk+177)
			random := rand.New(rand.NewSource(13))
			_, err := random.Read(payload)
			require.NoError(t, err)
			_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("original version"))
			require.NoError(t, err)
			_, _, err = s.Stage(ctx, entry.ID, nil, bytes.NewReader(payload))
			require.NoError(t, err)
			r, err := history.Open(ctx, opt)
			require.NoError(t, err)
			_, err = r.Ingest(ctx, s)
			require.NoError(t, err)
			page, err := r.List(ctx, history.Query{Kind: "local_saved"})
			require.NoError(t, err)
			require.Len(t, page.Versions, 2)
			ref := page.Versions[0].Bodies["local"]
			binary := opt.GitExecutable
			if binary == "" {
				binary, err = exec.LookPath("git")
				require.NoError(t, err)
			}
			git := func(dir string, args ...string) []byte {
				t.Helper()
				command := exec.CommandContext(ctx, binary, append([]string{"--git-dir=" + dir}, args...)...)
				raw, err := command.Output()
				require.NoError(t, err)
				return raw
			}
			if mode == "packed" {
				originalGit := filepath.Join(opt.Dir, "history.git")
				git(originalGit, "-c", "gc.cruftPacks=false", "gc", "--prune=now")
				require.NoFileExists(t, filepath.Join(originalGit, "objects", ref.OID[:2], ref.OID[2:]))
			}
			source, acknowledged, err := s.HistoryCursor(ctx)
			require.NoError(t, err)
			policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
				Acknowledged: map[string]uint64{source: acknowledged}}
			job, err := r.StartMaintenance(ctx, policy)
			require.NoError(t, err)
			require.Equal(t, 1, job.PlannedVersions)
			candidate := filepath.Join(opt.Dir, filepath.FromSlash(job.CandidateEpoch))
			spool := filepath.Join(filepath.Dir(candidate), "body-copy.part")
			budget := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: chunk}
			corrupt := strings.HasSuffix(mode, "corrupt")
			for batch := 1; batch <= 5; batch++ {
				resumed, err := r.StepMaintenance(ctx, job, budget)
				if mode == "last_chunk_corrupt" && batch == 3 {
					require.ErrorIs(t, err, history.ErrIntegrity)
					require.Zero(t, resumed.CompletedVersions)
					break
				}
				require.NoError(t, err, "batch %d", batch)
				require.Zero(t, resumed.CompletedVersions)
				require.Empty(t, resumed.CandidateHead)
				require.Equal(t, job.ID, resumed.ID)
				require.Equal(t, int64(batch*chunk), resumed.CopiedBytesInVersion)
				data, err := os.ReadFile(spool)
				require.NoError(t, err)
				require.Equal(t, batch*chunk, len(data))
				if mode != "earlier_chunk_corrupt" {
					require.Equal(t, sha256.Sum256(payload[:batch*chunk]), sha256.Sum256(data))
				}
				if batch == 2 {
					file, err := os.OpenFile(spool, os.O_WRONLY, 0600)
					require.NoError(t, err)
					if corrupt {
						at := 1
						if mode == "last_chunk_corrupt" {
							at = chunk + 1
						}
						_, err = file.WriteAt([]byte{payload[at] ^ 0xff}, int64(at))
					} else {
						// Represents bytes written before a killed process persisted the checkpoint.
						_, err = file.WriteAt([]byte("uncommitted tail"), int64(len(data)))
					}
					require.NoError(t, err)
					require.NoError(t, file.Close())
				}
				r, err = history.Open(ctx, opt)
				require.NoError(t, err)
				next, err := r.StartMaintenance(ctx, policy)
				require.NoError(t, err)
				require.Equal(t, resumed, next)
			}
			if mode != "last_chunk_corrupt" {
				finished, err := r.StepMaintenance(ctx, job, budget)
				if corrupt {
					require.ErrorIs(t, err, history.ErrIntegrity)
					require.Zero(t, finished.CompletedVersions)
					require.Empty(t, finished.CandidateHead)
				} else {
					require.NoError(t, err)
					require.Equal(t, 1, finished.CompletedVersions)
					require.Equal(t, "catching_up", finished.Phase)
					require.Zero(t, finished.CopiedBytesInVersion)
					require.NotEmpty(t, finished.CandidateHead)
					require.Equal(t, sha256.Sum256(payload), sha256.Sum256(git(candidate, "cat-file", "blob", ref.OID)))
					require.NoFileExists(t, spool)
				}
			}
			stillActive, err := r.List(ctx, history.Query{Kind: "local_saved"})
			require.NoError(t, err)
			require.Len(t, stillActive.Versions, 2)
			body, err := r.Read(ctx, page.Versions[0].ID, "local")
			require.NoError(t, err)
			require.Equal(t, sha256.Sum256(payload), sha256.Sum256(body))
		})
	}
}
