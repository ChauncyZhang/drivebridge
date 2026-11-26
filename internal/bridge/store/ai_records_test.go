package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestAIRulesReaderFloorAndLegacyProof(t *testing.T) {
	s, dir, scope := openTest(t)
	var before string
	require.NoError(t, s.view(ctx, func(tx *bolt.Tx) error {
		before = string(tx.Bucket([]byte("meta")).Get([]byte("schema_version")))
		return nil
	}))
	ref := model.AIBundleRef{ID: strings.Repeat("a", 64), CodecVersion: 1, ProjectionVersion: 2}
	require.Error(t, s.PinAIBundle(ctx, "missing", ref), "an absent artifact cannot be used as historical proof")
	require.NoError(t, s.view(ctx, func(tx *bolt.Tx) error {
		require.Equal(t, before, string(tx.Bucket([]byte("meta")).Get([]byte("schema_version"))))
		return nil
	}))
	b, err := s.PutBlob(ctx, strings.NewReader("immutable rule artifact"))
	require.NoError(t, err)
	ref.ID = string(b)
	require.NoError(t, s.PinAIBundle(ctx, "task:one", ref))
	require.NoError(t, s.view(ctx, func(tx *bolt.Tx) error {
		require.Equal(t, "5", string(tx.Bucket([]byte("meta")).Get([]byte("schema_version"))))
		return nil
	}))
	require.NoError(t, s.Close())
	s, err = Open(dir)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.BindScope(ctx, scope))
	got, err := s.AIBundle(ctx, "task:one")
	require.NoError(t, err)
	require.Equal(t, ref, got)
	require.NoError(t, s.Validate(ctx))
}

func TestAIPinsSurviveCrashAndGC(t *testing.T) {
	s, dir, scope := openTest(t)
	b, err := s.PutBlob(ctx, strings.NewReader("pinned rules"))
	require.NoError(t, err)
	ref := model.AIBundleRef{ID: string(b), CodecVersion: 1, ProjectionVersion: 2}
	require.NoError(t, s.PinAIBundle(ctx, "task:live", ref))
	require.NoError(t, s.Close())
	s, err = Open(dir)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.BindScope(ctx, scope))
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(48 * time.Hour)})
	require.NoError(t, err)
	require.Equal(t, "pinned rules", read(t, s, b))
	require.NoError(t, s.ReleaseAIBundle(ctx, "task:live"))
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(48 * time.Hour)})
	require.NoError(t, err)
	_, err = s.ReadBlob(ctx, b)
	require.Error(t, err)
}

func TestAIStageCapturesBundle(t *testing.T) {
	s, _, _ := openTest(t)
	require.NoError(t, s.EnsureAIUpgradeBackup(ctx))
	b, err := s.PutBlob(ctx, strings.NewReader("fixed rule artifact"))
	require.NoError(t, err)
	ref := model.AIBundleRef{ID: string(b), CodecVersion: 1, ProjectionVersion: 2}
	s.currentAIBundle = func() model.AIBundleRef { return ref }
	e := entry(t, s, "text.md")
	e, j := stage(t, s, e, "first")
	require.Equal(t, ref, j.Bundle)
	ref.ID = strings.Repeat("f", 64)
	_, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("cannot use missing rules"))
	require.Error(t, err)
	current, err := s.Entry(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, e.Generation, current.Generation)
	loaded, err := s.Job(ctx, j.ID)
	require.NoError(t, err)
	require.Equal(t, string(b), loaded.Bundle.ID)
}

func TestAIStageRequiresPreparedUpgradeBackup(t *testing.T) {
	s, _, _ := openTest(t)
	blob, err := s.PutBlob(ctx, strings.NewReader("immutable bundle"))
	require.NoError(t, err)
	s.currentAIBundle = func() model.AIBundleRef {
		return model.AIBundleRef{ID: string(blob), CodecVersion: 1, ProjectionVersion: 2}
	}
	e := entry(t, s, "first.md")
	_, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("new body"))
	require.Error(t, err, "foreground save must not upgrade without a lifecycle backup")
	current, err := s.Entry(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, e.Generation, current.Generation)
}

func TestAIUpgradeBackupIsCompleteAndImmutable(t *testing.T) {
	s, _, _ := openTest(t)
	e, _ := stage(t, s, entry(t, s, "document.md"), "original")
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	destination := filepath.Join(root, "backup")
	manifest, err := s.BackupAIUpgrade(ctx, destination)
	require.NoError(t, err)
	require.Contains(t, manifest.Files, "store.db")
	body, err := os.ReadFile(filepath.Join(destination, "blobs", string(e.Local)))
	require.NoError(t, err)
	require.Equal(t, "original", string(body))
	_, err = s.BackupAIUpgrade(ctx, destination)
	require.Error(t, err, "never overwrite an earlier upgrade recovery point")
}
