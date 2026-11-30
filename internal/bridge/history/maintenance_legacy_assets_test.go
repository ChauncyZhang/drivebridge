package history

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func putFixtureAsset(t *testing.T, r *Repository, value string, age time.Time) (ref Ref, name string) {
	t.Helper()
	hash := maintenanceJSONHash([]byte(value))
	ref = Ref{Asset: hash, SHA256: hash, Size: int64(len(value))}
	name = filepath.Join(r.dir, "objects", hash)
	require.NoError(t, os.WriteFile(name, []byte(value), 0600))
	require.NoError(t, os.Chtimes(name, age, age))
	return
}

func TestReclaimLegacyAssetsWaitsForRetiredEpochAndVerifiesIdentity(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	r, err := Open(ctx, scaleOptions(root))
	require.NoError(t, err)
	now := time.Now().UTC()
	oldAt := now.Add(-70 * 24 * time.Hour)
	old, oldPath := putFixtureAsset(t, r, "retained only by the previous Git epoch", oldAt)
	keep, keepPath := putFixtureAsset(t, r, "active body and linked resource", oldAt)
	_, orphanPath := putFixtureAsset(t, r, "verified aged unreferenced", oldAt)
	_, young := putFixtureAsset(t, r, "young preparation file", now)
	_, alteredPath := putFixtureAsset(t, r, "authenticated file name whose bytes changed", oldAt)
	require.NoError(t, os.WriteFile(alteredPath, []byte("unrelated opaque bytes"), 0600))
	require.NoError(t, os.Chtimes(alteredPath, oldAt, oldAt))

	var head string
	for i, ref := range []Ref{old, keep} {
		head = commitLegacyFixtureVersion(t, r, head, uint64(i+1), oldAt.Add(time.Duration(i)*time.Second), ref)
	}
	policy := RetentionPolicy{Now: now, MinimumVersions: 1, Acknowledged: map[string]uint64{scaleSource: 2}}
	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, 1, job.PlannedVersions)
	for job.Phase != "ready_to_verify" {
		job, err = r.StepMaintenance(ctx, job, MaintenanceBudget{MaxBytes: 1 << 20, MaxVersions: 2})
		require.NoError(t, err)
	}
	proof, err := r.PublishMaintenance(ctx, job, func(context.Context) (RetentionPolicy, error) { return policy, nil })
	require.NoError(t, err)
	require.Equal(t, 1, proof.Expired)
	catalogue, err := r.loadCatalogue()
	require.NoError(t, err)
	require.Len(t, catalogue.Previous, 1)
	removed, err := r.ReclaimUnreferencedAssets(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.NoFileExists(t, orphanPath)
	require.FileExists(t, oldPath)
	require.FileExists(t, keepPath)
	require.FileExists(t, young)
	require.FileExists(t, alteredPath)
	before, err := r.Read(ctx, fmt.Sprintf("%s:2", scaleSource), "local")
	require.NoError(t, err)
	require.Equal(t, "active body and linked resource", string(before))
	removed, err = r.ReclaimRetiredHistory(ctx, catalogue.Previous[0].After.Add(time.Hour), func(context.Context) (RetentionPolicy, func(), error) { return policy, func() {}, nil })
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	removed, err = r.ReclaimUnreferencedAssets(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.NoFileExists(t, oldPath)
	require.FileExists(t, keepPath)
	require.FileExists(t, young)
	require.FileExists(t, alteredPath)
	after, err := r.Read(ctx, fmt.Sprintf("%s:2", scaleSource), "local")
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func commitLegacyFixtureVersion(t *testing.T, r *Repository, head string, seq uint64, at time.Time, ref Ref) string {
	t.Helper()
	id := fmt.Sprintf("%s:%d", scaleSource, seq)
	entry := model.Entry{ID: scaleEntry, ProfileID: scaleProfile, MountID: scaleMount, Remote: "legacy-asset.md", Kind: model.KindFile}
	v := Version{ID: id, Order: seq, RecordedAt: at, Event: model.HistoryEvent{ID: id, Source: scaleSource, Sequence: seq, ProfileID: scaleProfile,
		MountID: scaleMount, IdentityHash: scaleIdentity, Entry: entry, Kind: "local_saved", At: at, Bodies: map[string]model.BlobID{"local": model.BlobID(ref.SHA256)}},
		Bodies: map[string]Ref{"local": ref}, Media: map[string]Ref{"attachment": ref}}
	l := ledger{Schema: 1, Profile: scaleProfile, Identity: scaleIdentity, Order: seq, LastRecordedAt: at, Sources: map[string]uint64{scaleSource: seq}}
	next, err := r.commitVersion(context.Background(), head, l, v)
	require.NoError(t, err)
	return next
}

func TestReclaimLegacyAssetsRejectsStaleHeadsAndReplacementFiles(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	r, err := Open(ctx, scaleOptions(root))
	require.NoError(t, err)
	old := time.Now().UTC().Add(-40 * time.Hour)
	beforeRef, _ := putFixtureAsset(t, r, "existing original", old)
	head := commitLegacyFixtureVersion(t, r, "", 1, old, beforeRef)
	candidate, path := putFixtureAsset(t, r, "later archived reference", old)
	view, used, err := r.legacyAssetReferences(ctx)
	require.NoError(t, err)
	require.False(t, used[candidate.Asset])
	info, err := os.Lstat(path)
	require.NoError(t, err)
	file := legacyAssetFile{Path: path, Hash: candidate.Asset, Info: info}
	verified, err := legacyAssetFileMatches(ctx, file)
	require.NoError(t, err)
	require.True(t, verified)
	// The transaction must see an actual Git change made after the
	// unlocked hash proof. The file is now owned by the new history.
	reopened, err := Open(ctx, scaleOptions(root))
	require.NoError(t, err)
	require.NoError(t, reopened.locked(ctx, func(context.Context) error {
		commitLegacyFixtureVersion(t, reopened, head, 2, time.Now().UTC(), candidate)
		return nil
	}))
	removed, err := r.removeVerifiedLegacyAssets(ctx, filepath.Dir(path), view, []legacyAssetFile{file})
	require.ErrorIs(t, err, ErrMaintenanceChanged)
	require.Zero(t, removed)
	body, err := r.Read(ctx, fmt.Sprintf("%s:2", scaleSource), "local")
	require.NoError(t, err)
	require.Equal(t, "later archived reference", string(body))

	unrelated, name := putFixtureAsset(t, r, "same length", old)
	view, used, err = r.legacyAssetReferences(ctx)
	require.NoError(t, err)
	require.False(t, used[unrelated.Asset])
	info, err = os.Lstat(name)
	require.NoError(t, err)
	file = legacyAssetFile{Path: name, Hash: unrelated.Asset, Info: info}
	verified, err = legacyAssetFileMatches(ctx, file)
	require.NoError(t, err)
	require.True(t, verified)
	// Preserve even a same-size/mtime replacement with different identity.
	shadow := filepath.Join(filepath.Dir(name), "replacement")
	require.NoError(t, os.WriteFile(shadow, []byte("other value"), 0600))
	require.NoError(t, os.Chtimes(shadow, old, old))
	require.NoError(t, platform.ReplaceFile(shadow, name))
	removed, err = r.removeVerifiedLegacyAssets(ctx, filepath.Dir(name), view, []legacyAssetFile{file})
	require.NoError(t, err)
	require.Zero(t, removed)
	value, err := os.ReadFile(name)
	require.NoError(t, err)
	require.Equal(t, "other value", string(value))
}
