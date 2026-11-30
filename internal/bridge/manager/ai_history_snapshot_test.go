package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
)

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
