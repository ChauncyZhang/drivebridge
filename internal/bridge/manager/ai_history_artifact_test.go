package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestCleanCacheAndMountRemovalKeepOriginalAIDraftAndBundle(t *testing.T) {
	for _, mode := range []string{"original", "missing_blob_then_retry", "interrupted_after_seal"} {
		t.Run(mode, func(t *testing.T) { testOriginalAIArtifactHandoff(t, mode) })
	}
}

func testOriginalAIArtifactHandoff(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: "edited.md", Kind: model.KindDocx, Token: "draft-owner-token"})
	require.NoError(t, err)
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	const draft = "the full original edited draft"
	draftID, err := s.PutBlob(ctx, strings.NewReader(draft))
	require.NoError(t, err)
	bundleID, err := s.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	require.Equal(t, codec.Ref().ID, string(bundleID))
	ignoredID, err := s.PutBlob(ctx, strings.NewReader("unrelated bytes with the same digest as InputHash"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	path := func(id model.BlobID) string { return filepath.Join(owner.Root, "blobs", string(id)) }
	old := time.Now().Add(-2 * store.PreparedBlobGrace)
	for _, id := range []model.BlobID{draftID, bundleID, ignoredID} {
		require.NoError(t, os.Chtimes(path(id), old, old))
	}
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	repo := offlineCoordinatedChargeRepository(t, m, root)
	defer repo.Close()
	target := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: entry.ID}
	task, err := repo.Enqueue(ctx, target, "format", "original-format-input")
	require.NoError(t, err)
	task.Capture = &model.AICapture{Expected: model.AIExpected{Target: target, IdentityDigest: owner.Scope.IdentityHash,
		Generation: entry.Generation, DraftHash: string(draftID), DraftEdited: true, Bundle: codec.Ref(), InputHash: string(ignoredID)}}
	task.State = "completed"
	task, err = repo.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, repo.Prune(ctx, time.Now().Add(8*24*time.Hour)))
	evidence, err := repo.Evidence(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, evidence.Current.Capture, "the original draft now survives only in the immutable task evidence")
	require.NoError(t, repo.Close())

	_, err = m.CleanCache(ctx, target.MountID)
	require.NoError(t, err)
	for id, expected := range map[model.BlobID]string{draftID: draft, bundleID: string(codec.Artifact())} {
		data, err := os.ReadFile(path(id))
		require.NoError(t, err)
		require.Equal(t, expected, string(data))
	}
	require.NoFileExists(t, path(ignoredID), "an input digest must not be treated as a Store blob reference")
	switch mode {
	case "missing_blob_then_retry":
		require.NoError(t, os.Remove(path(draftID)))
		require.ErrorIs(t, m.DeleteMount(ctx, target.MountID), ErrHistoryProtectionSnapshot)
		require.DirExists(t, owner.Root)
		_, err := m.ResolveMount(ctx, string(target.MountID))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path(draftID), []byte(draft), 0600))
	case "interrupted_after_seal":
		projection, err := m.prepareRemovalAIProjection(ctx, owner, []ownership{owner})
		require.NoError(t, err)
		require.NoError(t, m.auditRemoval(ctx, owner, projection))
		spec, err := m.spec(ctx, target.MountID)
		require.NoError(t, err)
		record := removalRecord{Schema: 1, Mount: target.MountID, Owners: []ownership{owner}, Cache: spec.Paths.Cache, Mountpoint: spec.Mount.Mountpoint}
		require.NoError(t, atomicJSON(m.removalPath(target.MountID), record))
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.Mounts = nil
			return nil
		}))
		require.NoError(t, m.retireRemovedHistoryRoot(ctx, owner))
	}
	require.NoError(t, m.DeleteMount(ctx, target.MountID))
	require.NoDirExists(t, owner.Root)
	archive, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	page, err := archive.List(ctx, history.Query{EntryID: entry.ID, MountID: target.MountID})
	require.NoError(t, err)
	for role, expected := range map[string]string{model.HistoryArtifactDraft: draft, model.HistoryArtifactBundle: string(codec.Artifact())} {
		var versions []string
		for _, version := range page.Versions {
			if version.Event.Bodies[role] != "" {
				versions = append(versions, version.ID)
			}
		}
		require.Len(t, versions, 1, "only the exact %s artifact should be transferred", role)
		data, err := archive.Read(ctx, versions[0], role)
		require.NoError(t, err)
		require.Equal(t, expected, string(data))
	}
}

func TestDirectoryCaptureBundleSurvivesOriginalMountRemoval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: "directory", Kind: model.KindFolder, Token: "original-directory-token"})
	require.NoError(t, err)
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	inputHash := strings.Repeat("d", 64)
	require.NoError(t, s.PinAIBundle(ctx, "capture:"+inputHash, codec.Ref()))
	target := model.AITarget{Type: "directory_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: entry.ID}
	expected := model.AIExpected{Target: target, Generation: entry.Generation, InputHash: inputHash, Bundle: codec.Ref(),
		IdentityDigest: aiRootDigest([]any{owner.Scope, entry.ID, entry.Token, entry.Remote})}
	require.NotEqual(t, owner.Scope.IdentityHash, expected.IdentityDigest)
	require.NoError(t, s.CheckAICaptureReferences(ctx, model.AICaptureReferences{Expected: expected}))
	require.NoError(t, s.Close())
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	repo := offlineCoordinatedChargeRepository(t, m, root)
	defer repo.Close()
	task, err := repo.Enqueue(ctx, target, "diagnose", inputHash)
	require.NoError(t, err)
	task.State, task.Capture = "completed", &model.AICapture{Expected: expected, Kind: model.KindFolder}
	_, err = repo.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	require.NoError(t, m.DeleteMount(ctx, target.MountID))
	archive, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	page, err := archive.List(ctx, history.Query{MountID: target.MountID, EntryID: entry.ID})
	require.NoError(t, err)
	var archived string
	for _, version := range page.Versions {
		if version.Event.Bodies[model.HistoryArtifactBundle] == model.BlobID(codec.Ref().ID) {
			archived = version.ID
			break
		}
	}
	require.NotEmpty(t, archived, "a directory capture binds its own resource digest within the verified account")
	data, err := archive.Read(ctx, archived, model.HistoryArtifactBundle)
	require.NoError(t, err)
	require.Equal(t, codec.Artifact(), data)
}
