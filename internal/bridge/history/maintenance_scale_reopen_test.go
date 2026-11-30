package history

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHistoryMaintenanceReopensPublishedScaleProof(t *testing.T) {
	root := os.Getenv(scaleRootEnv)
	if root == "" {
		t.Skip("requires the completed physical scale fixture")
	}
	require.True(t, filepath.IsAbs(root))
	var report struct {
		Result        CompactResult `json:"result"`
		VerifiedBlobs int           `json:"retained_verified_blobs"`
		VerifiedBytes int64         `json:"retained_verified_bytes"`
	}
	_, err := readMaintenanceJSON(filepath.Join(root, "scale-acceptance.json"), 64<<10, &report)
	require.NoError(t, err)
	require.Equal(t, 4003, report.Result.Retained)
	require.Equal(t, 4002, report.VerifiedBlobs)
	corpus := scaleReadCorpus(t, root)
	require.Equal(t, 20000, corpus.Versions)
	ctx := context.Background()
	options := scaleOptions(root)
	activeFile := filepath.Join(options.Dir, "active.json")
	before, err := os.ReadFile(activeFile)
	require.NoError(t, err)
	r, err := Open(ctx, options)
	require.NoError(t, err)
	resumed, err := r.ResumeMaintenance(ctx, scalePolicy(corpus))
	require.NoError(t, err)
	require.Empty(t, resumed.ID, "published pointer must not restart old maintenance")
	catalogue, err := r.loadCatalogue()
	require.NoError(t, err)
	require.Equal(t, report.Result.Epoch, catalogue.Active)
	require.Len(t, catalogue.Previous, 1)
	require.DirExists(t, filepath.Join(options.Dir, filepath.FromSlash(catalogue.Previous[0].Git)))
	actual, err := r.allVersions(ctx)
	require.NoError(t, err)
	require.Len(t, actual, report.Result.Retained)
	var refs []Ref
	for _, v := range actual {
		if ref, ok := v.Bodies["local"]; ok {
			refs = append(refs, ref)
		}
	}
	require.Len(t, refs, report.VerifiedBlobs)
	bytes, err := checkScaleBodies(ctx, r, refs)
	require.NoError(t, err)
	require.Equal(t, report.VerifiedBytes, bytes)
	after, err := os.ReadFile(activeFile)
	require.NoError(t, err)
	require.Equal(t, before, after)
	t.Logf("reopened exact published catalogue and verified %d bodies covering %d bytes", len(refs), bytes)
}
