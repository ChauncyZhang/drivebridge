package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestDeleteMountArchivesSnapshotOwnedOnlyByAI(t *testing.T) {
	for _, mode := range []string{"normal", "corrupt_then_retry", "resumed_ready", "resumed_sealed", "document_media"} {
		t.Run(mode, func(t *testing.T) { testDeleteMountArchivesSnapshotOwnedOnlyByAI(t, mode) })
	}
}

func TestDeleteMountVerifiesPreviouslyArchivedAISnapshotAfterLocalEviction(t *testing.T) {
	for _, mode := range []string{"original_archive", "interrupted_after_seal", "missing_archive"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			m, owner := historyStoreOwner(t)
			s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
			require.NoError(t, err)
			defer s.Close()
			e, err := s.ObserveEntry(ctx, store.Observation{Remote: "already-archived.md", Kind: model.KindFile, Token: "original-archived-token"})
			require.NoError(t, err)
			at := time.Now().UTC()
			publish := func(content string, observed time.Time) model.Snapshot {
				t.Helper()
				sum := sha256.Sum256([]byte(content))
				snapshot, err := s.SaveFileSnapshot(ctx, e.Token, model.FileIdentity{Kind: model.FileIdentityObservation,
					ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: observed, CompletedAt: observed}, strings.NewReader(content))
				require.NoError(t, err)
				candidate, err := s.OfferRemote(ctx, e.ID, e.Generation, snapshot, snapshot.FileData)
				require.NoError(t, err)
				e, err = s.CommitPublication(ctx, candidate)
				require.NoError(t, err)
				return snapshot
			}
			const original = "the archived original file"
			snapshot := publish(original, at)
			for i := 1; i <= store.MinimumSnapshots; i++ {
				publish(strings.Repeat("newer version ", i), at.Add(time.Duration(i)*time.Second))
			}
			events, err := s.HistoryEvents(ctx, 0, 100)
			require.NoError(t, err)
			var archivedID, source string
			for _, event := range events {
				if event.RemoteSnapshot != nil && event.RemoteSnapshot.ID == snapshot.ID {
					archivedID, source = event.ID, event.Source
				}
			}
			require.NotEmpty(t, archivedID)
			r, err := m.historyRepository(ctx, owner.Scope.ProfileID)
			require.NoError(t, err)
			if mode == "missing_archive" {
				for _, event := range events {
					require.NoError(t, s.AckHistory(ctx, event.Sequence, event.ID))
				}
			} else {
				_, err = r.Ingest(ctx, s)
				require.NoError(t, err)
				data, err := r.Read(ctx, archivedID, "remote")
				require.NoError(t, err)
				require.Equal(t, original, string(data))
			}
			// Reproduce an older cache cleanup with no knowledge of the AI projection.
			_, err = s.GC(ctx, store.GCOptions{Now: at.Add(2 * store.SnapshotRetention)})
			require.NoError(t, err)
			_, err = s.Snapshot(ctx, snapshot.ID)
			require.ErrorIs(t, err, store.ErrNotFound)
			require.NoFileExists(t, filepath.Join(owner.Root, "blobs", string(snapshot.FileData)))
			require.NoError(t, s.Close())

			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			legacy, err := ai.OpenRepository(root)
			require.NoError(t, err)
			target := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: e.ID}
			task, err := legacy.Enqueue(ctx, target, "format", "archived-capture")
			require.NoError(t, err)
			task.Capture = &model.AICapture{RemoteSnapshot: snapshot.ID, Expected: model.AIExpected{Target: target, IdentityDigest: owner.Scope.IdentityHash}}
			task, err = legacy.SaveTask(ctx, task)
			require.NoError(t, err)
			require.NoError(t, legacy.Close())
			require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
			require.NoError(t, m.activateNativeChargeRoots(ctx))
			current := offlineCoordinatedChargeRepository(t, m, root)
			bound, err := m.bindAIHistoricalTarget(ctx, current, task.ID, task.Revision, owner)
			require.NoError(t, err)
			require.NotEmpty(t, bound.TargetBinding)
			require.NoError(t, current.Close())
			projection, err := m.prepareRemovalAIProjection(ctx, owner, []ownership{owner})
			require.NoError(t, err)
			require.True(t, projection.references[model.HistorySnapshotReference{MountID: target.MountID, EntryID: e.ID, SnapshotID: snapshot.ID, Source: source}])

			if mode == "interrupted_after_seal" {
				spec, err := m.spec(ctx, owner.Scope.MountID)
				require.NoError(t, err)
				record := removalRecord{Schema: 1, Mount: spec.Mount.ID, Owners: []ownership{owner}, Cache: spec.Paths.Cache, Mountpoint: spec.Mount.Mountpoint}
				require.NoError(t, atomicJSON(m.removalPath(record.Mount), record))
				require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
					c.Mounts = nil
					return nil
				}))
				require.NoError(t, m.retireRemovedHistoryRoot(ctx, owner))
			}
			err = m.DeleteMount(ctx, owner.Scope.MountID)
			if mode == "missing_archive" {
				require.ErrorIs(t, err, ErrHistoryProtectionSnapshot)
				require.DirExists(t, owner.Root)
				_, err := m.ResolveMount(ctx, string(owner.Scope.MountID))
				require.NoError(t, err, "an old Store receipt alone cannot authorize deletion")
				return
			}
			require.NoError(t, err)
			require.NoDirExists(t, owner.Root)
			page, err := r.List(ctx, history.Query{MountID: target.MountID, EntryID: e.ID})
			require.NoError(t, err)
			var kept []string
			for _, version := range page.Versions {
				if version.Event.RemoteSnapshot != nil && version.Event.RemoteSnapshot.ID == snapshot.ID {
					kept = append(kept, version.ID)
				}
			}
			require.Equal(t, []string{archivedID}, kept, "reuse the verified original version")
			data, err := r.Read(ctx, archivedID, "remote")
			require.NoError(t, err)
			require.Equal(t, original, string(data))
		})
	}
}

func testDeleteMountArchivesSnapshotOwnedOnlyByAI(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	kind := model.KindFile
	if mode == "document_media" {
		kind = model.KindDocx
	}
	e, err := s.ObserveEntry(ctx, store.Observation{Remote: "observed-only.md", Kind: kind, Token: "original-observed-token"})
	require.NoError(t, err)
	const original = "the original bytes existed only in this Store cache"
	sum := sha256.Sum256([]byte(original))
	now := time.Now().UTC()
	var snapshot model.Snapshot
	if mode == "document_media" {
		put := func(content string) model.BlobID {
			b, err := s.PutBlob(ctx, strings.NewReader(content))
			require.NoError(t, err)
			return b
		}
		snapshot, err = s.SaveSnapshot(ctx, model.Snapshot{Token: e.Token, Revision: "original-revision", Markdown: put(original),
			XML: put("<document><image/></document>"), BlockMap: put(`{"original":true}`)})
		require.NoError(t, err)
		sibling := snapshot
		sibling.ID = ""
		sibling.DocMedia = map[string]model.BlobID{"image.png": put("original image bytes")}
		_, err = s.SaveSnapshot(ctx, sibling)
	} else {
		snapshot, err = s.SaveFileSnapshot(ctx, e.Token, model.FileIdentity{Kind: model.FileIdentityObservation,
			ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: now, CompletedAt: now}, strings.NewReader(original))
	}
	require.NoError(t, err)
	events, err := s.HistoryEvents(ctx, 0, 10)
	require.NoError(t, err)
	for _, event := range events {
		require.Nil(t, event.RemoteSnapshot, "the observation was cached without publication to the entry or history")
	}
	require.NoError(t, s.Close())
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	aiRepo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	target := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: e.ID}
	task, err := aiRepo.Enqueue(ctx, target, "format", "original-capture")
	require.NoError(t, err)
	task.Capture = &model.AICapture{RemoteSnapshot: snapshot.ID, Expected: model.AIExpected{Target: target, IdentityDigest: owner.Scope.IdentityHash}}
	task.State = "completed"
	_, err = aiRepo.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, aiRepo.Prune(ctx, now.Add(8*24*time.Hour)))
	require.NoError(t, aiRepo.Close())
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	refs := map[model.HistorySnapshotReference]bool{{MountID: target.MountID, EntryID: e.ID, SnapshotID: snapshot.ID}: true}
	var expectedVersion string
	switch mode {
	case "corrupt_then_retry":
		s, err := m.openHistoryStore(ctx, owner, store.Options{}, false)
		require.NoError(t, err)
		staged, err := s.ArchiveAIRetirementHistory(ctx, refs, nil)
		require.NoError(t, err)
		require.Len(t, staged, 1)
		expectedVersion = staged[0].ID
		require.NoError(t, s.Close())
		path := filepath.Join(owner.Root, "blobs", string(snapshot.FileData))
		require.NoError(t, os.WriteFile(path, []byte("damaged original"), 0600))
		require.Error(t, m.DeleteMount(ctx, owner.Scope.MountID))
		require.DirExists(t, owner.Root)
		_, err = m.ResolveMount(ctx, string(owner.Scope.MountID))
		require.NoError(t, err, "failed archival must keep the mapping and original Store")
		require.NoError(t, os.WriteFile(path, []byte(original), 0600))
	case "resumed_ready", "resumed_sealed":
		spec, err := m.spec(ctx, owner.Scope.MountID)
		require.NoError(t, err)
		if mode == "resumed_sealed" {
			require.NoError(t, m.auditRemoval(ctx, owner, historyAIProjection{references: refs}))
		}
		record := removalRecord{Schema: 1, Mount: spec.Mount.ID, Owners: []ownership{owner}, Cache: spec.Paths.Cache, Mountpoint: spec.Mount.Mountpoint}
		require.NoError(t, atomicJSON(m.removalPath(record.Mount), record))
		require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
			c.Mounts = nil
			return nil
		}))
		if mode == "resumed_sealed" {
			require.NoError(t, m.retireRemovedHistoryRoot(ctx, owner))
			require.DirExists(t, owner.Root, "interruption left the sealed Store on disk")
		}
	}
	require.NoError(t, m.DeleteMount(ctx, owner.Scope.MountID))
	require.NoDirExists(t, owner.Root)
	r, err := m.historyRepository(ctx, owner.Scope.ProfileID)
	require.NoError(t, err)
	page, err := r.List(ctx, history.Query{EntryID: e.ID})
	require.NoError(t, err)
	var archived string
	for _, version := range page.Versions {
		if sn := version.Event.RemoteSnapshot; sn != nil && sn.ID == snapshot.ID {
			require.Empty(t, archived, "retry must not duplicate the handoff")
			require.Equal(t, snapshot, *sn)
			archived = version.ID
		}
	}
	require.NotEmpty(t, archived, "the exact capture snapshot must survive deletion of its original Store")
	if expectedVersion != "" {
		require.Equal(t, expectedVersion, archived)
	}
	body, err := r.Read(ctx, archived, "remote")
	require.NoError(t, err)
	require.Equal(t, original, string(body))
	if mode == "document_media" {
		image, err := r.Read(ctx, archived, "media:remote:image.png")
		require.NoError(t, err)
		require.Equal(t, "original image bytes", string(image))
	}
}

func TestCleanCacheKeepsSnapshotReferencedByOriginalAIArchive(t *testing.T) {
	for _, mode := range []string{"offline", "live", "scheduled"} {
		t.Run(mode, func(t *testing.T) {
			testCleanCacheKeepsSnapshotReferencedByOriginalAIArchive(t, mode)
		})
	}
}

func testCleanCacheKeepsSnapshotReferencedByOriginalAIArchive(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	entry, err := s.ObserveEntry(ctx, store.Observation{Remote: "cache.md", Kind: model.KindFile, Token: "cache-provider-file"})
	require.NoError(t, err)
	var snapshots []model.Snapshot
	for _, content := range []string{"only AI references this cache", "unused old cached body", "cached 2", "cached 3", "cached 4", "cached 5", "cached 6", "cached 7", "cached 8", "cached 9", "cached 10", "cached 11"} {
		sum := sha256.Sum256([]byte(content))
		now := time.Now().UTC()
		snapshot, err := s.SaveFileSnapshot(ctx, entry.Token, model.FileIdentity{Kind: model.FileIdentityObservation,
			ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: now, CompletedAt: now}, strings.NewReader(content))
		require.NoError(t, err)
		snapshots = append(snapshots, snapshot)
	}
	_, err = s.AdoptFileSnapshot(ctx, entry.ID, entry.Generation, snapshots[len(snapshots)-1].ID)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	oldAge := time.Now().Add(-120 * 24 * time.Hour)
	db, err := bolt.Open(filepath.Join(owner.Root, "store.db"), 0600, nil)
	require.NoError(t, err)
	for _, snapshot := range snapshots[:2] {
		require.NoError(t, os.Chtimes(filepath.Join(owner.Root, "blobs", string(snapshot.FileData)), oldAge, oldAge))
	}
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte("snapshots"))
		for _, snapshot := range snapshots[:2] {
			key := []byte(snapshot.ID)
			var record map[string]json.RawMessage
			if err := json.Unmarshal(bucket.Get(key), &record); err != nil {
				return err
			}
			var err error
			record["saved_at"], err = json.Marshal(oldAge)
			if err != nil {
				return err
			}
			raw, err := json.Marshal(record)
			if err != nil {
				return err
			}
			if err = bucket.Put(key, raw); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, db.Close())
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	original, err := ai.OpenRepository(root)
	require.NoError(t, err)
	aiTarget := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: entry.ID}
	task, err := original.Enqueue(ctx, aiTarget, "format", "critical-original")
	require.NoError(t, err)
	task.Capture = &model.AICapture{Expected: model.AIExpected{Target: aiTarget, IdentityDigest: owner.Scope.IdentityHash}, RemoteSnapshot: snapshots[0].ID}
	task.State = "completed"
	task, err = original.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, original.Prune(ctx, time.Now().Add(8*24*time.Hour)))
	evidence, err := original.Evidence(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, evidence.Current.Capture)
	require.Len(t, evidence.Archived, 1)
	require.NoError(t, original.Close())
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	spec, err := m.spec(ctx, owner.Scope.MountID)
	require.NoError(t, err)
	if mode == "offline" {
		_, err = m.CleanCache(ctx, owner.Scope.MountID)
		require.NoError(t, err)
		s, err = m.openHistoryStore(ctx, owner, store.Options{}, false)
		require.NoError(t, err)
		defer s.Close()
	} else {
		s, err = m.openHistoryStore(ctx, owner, store.Options{}, false)
		require.NoError(t, err)
		defer s.Close()
		if mode == "live" {
			w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
			stop, err := m.serveWorker(w)
			require.NoError(t, err)
			defer stop()
			_, err = m.CleanCache(ctx, owner.Scope.MountID)
			require.NoError(t, err)
		} else {
			other, err := s.ObserveEntry(ctx, store.Observation{Remote: "unrelated.md", Kind: model.KindFile, Token: "unrelated-provider-file"})
			require.NoError(t, err)
			content := "unrelated visible body"
			sum := sha256.Sum256([]byte(content))
			now := time.Now().UTC()
			saved, err := s.SaveFileSnapshot(ctx, other.Token, model.FileIdentity{Kind: model.FileIdentityObservation,
				ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: now, CompletedAt: now}, strings.NewReader(content))
			require.NoError(t, err)
			_, err = s.AdoptFileSnapshot(ctx, other.ID, other.Generation, saved.ID)
			require.NoError(t, err)
			stale, err := m.prepareCleanCacheAdmission(ctx, spec)
			require.NoError(t, err)
			repository := offlineCoordinatedChargeRepository(t, m, root)
			require.NoError(t, repository.PublishRules(ctx, []model.AIRuleRecord{{Rule: model.AILearnedRule{ID: uuid.NewString(), MountID: owner.Scope.MountID},
				Evidence: model.AILearningEvidence{Kind: "recovery"}}}))
			require.NoError(t, repository.Close())
			_, err = sweepCleanBodies(ctx, s, &sweepVFS{}, sweepPublisher, 0, 1, now, stale)
			require.ErrorIs(t, err, ErrHistoryProtectionSnapshot)
			_, err = s.Snapshot(ctx, snapshots[1].ID)
			require.NoError(t, err, "a stale proof must stop cleanup before mutating the Store")
			fresh, err := m.prepareCleanCacheAdmission(ctx, spec)
			require.NoError(t, err)
			result, err := sweepCleanBodies(ctx, s, &sweepVFS{}, sweepPublisher, 0, 1, now, fresh)
			require.NoError(t, err)
			require.Equal(t, 1, result.EvictedEntries)
			unrelated, err := s.Entry(ctx, other.ID)
			require.NoError(t, err)
			require.Empty(t, unrelated.Visible)
			protected, err := s.Entry(ctx, entry.ID)
			require.NoError(t, err)
			require.NotEmpty(t, protected.Visible)
		}
	}
	snapshot, err := s.Snapshot(ctx, snapshots[0].ID)
	require.NoError(t, err, "cache GC must keep the snapshot from the verified original AI archive")
	body, err := os.ReadFile(filepath.Join(owner.Root, "blobs", string(snapshot.FileData)))
	require.NoError(t, err)
	require.Equal(t, "only AI references this cache", string(body))
	_, err = s.Snapshot(ctx, snapshots[1].ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.NoFileExists(t, filepath.Join(owner.Root, "blobs", string(snapshots[1].FileData)))
}

func TestHistoryPublicationRetainsSnapshotReferencedByNewAIArchive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	m, owner := historyStoreOwner(t)
	s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
	require.NoError(t, err)
	defer s.Close()
	e, err := s.ObserveEntry(ctx, store.Observation{Remote: "history.md", Kind: model.KindFile, Token: "original-provider-file"})
	require.NoError(t, err)
	var snapshots []model.SnapshotID
	for _, content := range []string{"only AI needs this original", "this version may expire", "current body"} {
		sum := sha256.Sum256([]byte(content))
		now := time.Now().UTC()
		snapshot, err := s.SaveFileSnapshot(ctx, e.Token, model.FileIdentity{Kind: model.FileIdentityObservation,
			ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), StartedAt: now, CompletedAt: now}, strings.NewReader(content))
		require.NoError(t, err)
		p, err := s.OfferRemote(ctx, e.ID, e.Generation, snapshot, snapshot.FileData)
		require.NoError(t, err)
		e, err = s.CommitPublication(ctx, p)
		require.NoError(t, err)
		snapshots = append(snapshots, e.RemoteCheckpoint)
	}
	target := historyMaintenanceTarget{Profile: owner.Scope.ProfileID, Identity: owner.Scope.IdentityHash, StateDir: filepath.Dir(filepath.Dir(owner.Root))}
	r, err := m.historyRepositoryAt(ctx, target)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	page, err := r.List(ctx, history.Query{})
	require.NoError(t, err)
	versions := map[model.SnapshotID]string{}
	for _, v := range page.Versions {
		if v.Event.RemoteSnapshot != nil {
			versions[v.Event.RemoteSnapshot.ID] = v.ID
		}
	}
	require.Contains(t, versions, snapshots[0])
	require.Contains(t, versions, snapshots[1])
	storeProof, err := s.HistoryProtection(ctx)
	require.NoError(t, err)
	require.NotContains(t, storeProof.Versions, versions[snapshots[0]])
	require.NoError(t, s.Close())
	// The old AI repository has no Store in that StateDir. Its durable AI
	// roster entry is the only owner witness after the config moved back.
	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = filepath.Join(filepath.Dir(target.StateDir), "previous-ai-state")
		return nil
	}))
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	old, err := ai.OpenProtectedRepository(ctx, root, ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile()),
		Accounts: []ai.RepositoryAccount{{ProfileID: target.Profile, IdentityHash: target.Identity}}}, m.domain, ai.RepositoryOptions{})
	require.NoError(t, err)
	require.NoError(t, old.Close())
	require.NoError(t, m.enrollCurrentAIChargeRoot(ctx, root))
	require.NoError(t, m.activateNativeChargeRoots(ctx))
	require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
		c.StateDir = target.StateDir
		return nil
	}))
	maintenanceTime := time.Now().Add(120 * 24 * time.Hour)
	policy, release, err := m.acquireHistoryMaintenanceSnapshot(ctx, target)
	require.NoError(t, err)
	release()
	policy.Now, policy.MinimumVersions = maintenanceTime, 1
	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	advance := func(job history.MaintenanceJob) history.MaintenanceJob {
		t.Helper()
		for range 12 {
			if job.Phase == "ready_to_verify" {
				return job
			}
			job, err = r.StepMaintenance(ctx, job, history.MaintenanceBudget{MaxVersions: 4, MaxBytes: 1 << 20})
			require.NoError(t, err)
		}
		t.Fatalf("incomplete candidate phase %s", job.Phase)
		return job
	}
	job = advance(job)
	stale, err := m.prepareHistoryAIProjection(ctx, target)
	require.NoError(t, err)
	require.Empty(t, stale.references)
	repository := offlineCoordinatedChargeRepository(t, m, root)
	aiTarget := model.AITarget{Type: "file_entry", MountID: owner.Scope.MountID, ProfileID: owner.Scope.ProfileID, EntryID: e.ID}
	task, err := repository.Enqueue(ctx, aiTarget, "format", "original-input")
	require.NoError(t, err)
	task.Capture = &model.AICapture{Expected: model.AIExpected{Target: aiTarget, IdentityDigest: owner.Scope.IdentityHash}, RemoteSnapshot: snapshots[0]}
	task.State = "completed"
	task, err = repository.SaveTask(ctx, task)
	require.NoError(t, err)
	require.NoError(t, repository.Prune(ctx, maintenanceTime))
	evidence, err := repository.Evidence(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, evidence.Current.Capture)
	require.Len(t, evidence.Archived, 1)
	require.NoError(t, repository.Close())
	tryPublish := func(job history.MaintenanceJob, projection historyAIProjection) error {
		var release func()
		defer func() {
			if release != nil {
				release()
			}
		}()
		_, err := r.PublishMaintenance(ctx, job, func(owned context.Context) (history.RetentionPolicy, error) {
			p, done, err := m.acquireHistoryMaintenanceWithAI(owned, target, projection)
			release = done
			p.Now, p.MinimumVersions = maintenanceTime, 1
			return p, err
		})
		return err
	}
	require.ErrorIs(t, tryPublish(job, stale), ErrHistoryProtectionSnapshot, "the prepared source revision changed before account exclusion")
	prepared, err := m.prepareHistoryAIProjection(ctx, target)
	require.NoError(t, err)
	publication := tryPublish(job, prepared)
	require.ErrorIs(t, publication, history.ErrMaintenanceChanged, "new archived AI input must stop the stale candidate from publishing")
	expanded, changed, err := r.ExpandMaintenance(ctx, publication)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, tryPublish(advance(expanded), prepared))
	body, err := r.Read(ctx, versions[snapshots[0]], "remote")
	require.NoError(t, err)
	require.Equal(t, "only AI needs this original", string(body))
	_, err = r.Version(ctx, versions[snapshots[1]])
	require.Error(t, err, "the unrelated expired version is eligible for expiry")

	// The other version now survives only inside the retired Git epoch. A
	// rule committed after publication must also be seen before physical GC.
	repository = offlineCoordinatedChargeRepository(t, m, root)
	defer repository.Close()
	require.NoError(t, repository.PublishRules(ctx, []model.AIRuleRecord{{Rule: model.AILearnedRule{ID: uuid.NewString(), MountID: owner.Scope.MountID},
		Evidence: model.AILearningEvidence{Kind: "repair", Repair: &model.AICompletedRepair{
			Receipt: model.AIApplyReceipt{EntryID: e.ID}, FinalSnapshot: snapshots[1]}}, Quarantined: true}}))
	stop, err := m.serveAI(ctx, root, repository, nil, &ai.Runner{Repository: repository})
	require.NoError(t, err)
	defer stop()
	live, err := m.prepareHistoryAIProjection(ctx, target)
	require.NoError(t, err)
	require.Len(t, live.owners, 1)
	require.False(t, live.owners[0].observed.Offline)
	require.Len(t, live.references, 2)
	removed, err := r.ReclaimRetiredHistory(ctx, maintenanceTime, func(owned context.Context) (history.RetentionPolicy, func(), error) {
		p, release, err := m.acquireHistoryMaintenanceWithAI(owned, target, live)
		p.Now, p.MinimumVersions = maintenanceTime, 1
		return p, release, err
	})
	require.NoError(t, err)
	require.Zero(t, removed)
	require.DirExists(t, filepath.Join(target.StateDir, "history", string(target.Profile), filepath.FromSlash(job.SourceEpoch)))
}

func TestMaintenanceSnapshotIncludesHistoricalRootOutsideCurrentConfig(t *testing.T) {
	for _, mode := range []string{"live_and_historical", "historical_owner_busy", "historical_alias_owner_busy", "historical_root_missing", "registered_empty", "unknown_configured_store", "changed_repo_binding"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			m, current := historyStoreOwner(t)
			spec, err := m.spec(ctx, current.Scope.MountID)
			require.NoError(t, err)
			open := func(o ownership, label string) (*store.Store, model.HistoryProtection) {
				t.Helper()
				s, err := m.openHistoryStore(ctx, o, store.Options{}, true)
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				entry, err := s.EnsureEntry(ctx, "protected.txt", model.KindFile)
				require.NoError(t, err)
				_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader(label))
				require.NoError(t, err)
				got, err := s.HistoryProtection(ctx)
				require.NoError(t, err)
				require.NotEmpty(t, got.Versions)
				return s, got
			}
			root := filepath.Dir(filepath.Dir(current.Root))
			target := historyMaintenanceTarget{Profile: current.Scope.ProfileID, Identity: current.Scope.IdentityHash, StateDir: root}
			if mode == "unknown_configured_store" {
				s, err := store.OpenProtected(ctx, current.Root, current.Scope, m.domain, store.Options{})
				require.NoError(t, err)
				require.NoError(t, s.Close())
			}
			historical := current
			historical.Scope.MountID = model.MountID(uuid.NewString())
			historical.Root = filepath.Join(root, "mounts", string(historical.Scope.MountID))
			historical.VFSRoot = filepath.Join(historical.Root, "vfs")
			archived, wantArchived := open(historical, "historical original protected body")
			if mode != "historical_owner_busy" {
				require.NoError(t, archived.Close())
			}
			if mode == "historical_alias_owner_busy" {
				alias := historical
				alias.ConfigFile = filepath.Join(filepath.Dir(historical.ConfigFile), "alternate.json")
				_, err := m.registerHistoryRoot(ctx, alias)
				require.NoError(t, err)
				_, err = m.bindHistoryRoot(ctx, alias, wantArchived.Source)
				require.NoError(t, err)
				lock, err := privateLock(m.runtimeLockPath(historical.Scope.MountID))
				require.NoError(t, err)
				defer lock.Close()
				owned, err := lock.TryLock()
				require.NoError(t, err)
				require.True(t, owned)
			}
			if mode == "historical_root_missing" {
				require.NoError(t, os.Rename(historical.Root, historical.Root+"-isolated"))
			}
			var wantCurrent model.HistoryProtection
			switch mode {
			case "registered_empty":
				_, err := m.registerHistoryRoot(ctx, current)
				require.NoError(t, err)
			case "unknown_configured_store":
			default:
				s, expected := open(current, "current original protected body")
				wantCurrent = expected
				w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
				stop, err := m.serveWorker(w)
				require.NoError(t, err)
				defer stop()
			}
			if mode == "changed_repo_binding" {
				target.StateDir = filepath.Join(root, "an-older-state-dir")
			}
			got, release, err := m.acquireHistoryMaintenanceSnapshot(ctx, target)
			switch mode {
			case "historical_owner_busy", "historical_alias_owner_busy", "historical_root_missing", "unknown_configured_store", "changed_repo_binding":
				require.ErrorIs(t, err, ErrHistoryProtectionSnapshot)
				require.Nil(t, release)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, release)
			defer release()
			require.Contains(t, got.Acknowledged, wantArchived.Source)
			require.Equal(t, wantArchived.Acknowledged, got.Acknowledged[wantArchived.Source])
			if wantCurrent.Source == "" {
				require.Len(t, got.Acknowledged, 1)
			} else {
				require.Len(t, got.Acknowledged, 2)
				require.Equal(t, wantCurrent.Acknowledged, got.Acknowledged[wantCurrent.Source])
			}
			for _, id := range append(wantArchived.Versions, wantCurrent.Versions...) {
				require.True(t, got.Protected[id])
			}

			blocked, stop := context.WithTimeout(ctx, 80*time.Millisecond)
			defer stop()
			unlock, err := platform.AcquireHistoryProtectionAt(blocked, m.domain, target.Identity, true)
			if unlock != nil {
				unlock()
			}
			require.Error(t, err, "policy and source proofs must remain inside the account barrier")
			configWait, stopConfig := context.WithTimeout(ctx, 80*time.Millisecond)
			defer stopConfig()
			releaseConfig, err := m.configWriterLock(configWait)
			if releaseConfig != nil {
				releaseConfig()
			}
			require.Error(t, err, "configuration cannot change before the operation commits")
		})
	}
}
