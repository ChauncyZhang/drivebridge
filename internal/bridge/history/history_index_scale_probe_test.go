package history

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestHistoryIndexColdScalePackedSource(t *testing.T) {
	source := os.Getenv(scaleRootEnv)
	if source == "" {
		t.Skip("reads the independently generated packed scale corpus")
	}
	certificate := scaleReadCorpus(t, source)
	require.Equal(t, scaleVersions, certificate.Versions)
	probe, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	ctx := context.Background()
	opt := scaleOptions(probe)
	r, err := Open(ctx, opt)
	require.NoError(t, err)
	// Only the independent probe index and refs are writes. Git resolves
	// immutable source objects from the actual certified fixture packs.
	packRoot := filepath.Join(source, "history", "history.git", "objects")
	require.DirExists(t, filepath.Join(packRoot, "pack"))
	require.NoError(t, writePrivate(filepath.Join(r.gitDir, "objects", "info", "alternates"), []byte(packRoot+"\n")))
	_, err = r.git(ctx, nil, "update-ref", "refs/heads/history", certificate.Head)
	require.NoError(t, err)
	began := time.Now()
	r, err = Open(ctx, opt)
	require.NoError(t, err)
	fmt.Fprintf(os.Stdout, "cold batched index versions=%d elapsed=%s\n", certificate.Versions, time.Since(began))
	versions, err := r.allVersions(ctx)
	require.NoError(t, err)
	require.Len(t, versions, certificate.Versions)
	for _, i := range []int{0, len(versions) / 2, len(versions) - 1} {
		v := versions[i]
		require.Equal(t, uint64(i+1), v.Order)
		body, err := r.Read(ctx, v.ID, "local")
		require.NoError(t, err)
		sum := sha256.Sum256(body)
		require.Equal(t, v.Bodies["local"].SHA256, hex.EncodeToString(sum[:]))
	}
	policy := scalePolicy(certificate)
	policy.Protected = make(map[string]bool, len(versions))
	for _, v := range versions {
		policy.Protected[v.ID] = true
	}
	_, err = r.StartMaintenance(ctx, policy)
	require.ErrorIs(t, err, ErrMaintenanceProtectedBudget)
	var details *MaintenanceSpaceError
	require.ErrorAs(t, err, &details)
	require.Equal(t, uint64(certificate.PayloadBytes), details.Storage.ProtectedBytes)
	require.Equal(t, uint64(model.DefaultHistoryPolicy().MaxBytes), details.Storage.BudgetBytes)
	require.NoFileExists(t, filepath.Join(opt.Dir, maintenanceRecordName))
	active, err := r.head(ctx)
	require.NoError(t, err)
	require.Equal(t, certificate.Head, active)
	fmt.Fprintf(os.Stdout, "default budget protected actual bytes=%d configured budget=%d\n", details.Storage.ProtectedBytes, details.Storage.BudgetBytes)
}
