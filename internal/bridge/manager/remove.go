package manager

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

var ErrMountUnsynced = errors.New("mount has unsynchronized local work")
var ErrHistoryPending = errors.New("mount history is not archived yet")
var ErrCleanupPending = errors.New("mount deleted; cache cleanup will retry")

type removalRecord struct {
	Schema            int           `json:"schema"`
	Mount             model.MountID `json:"mount"`
	Owners            []ownership   `json:"owners"`
	Cache, Mountpoint string
}

func (m *Manager) removalPath(id model.MountID) string {
	return filepath.Join(m.ownerDir(), "removals", string(id)+".json")
}

// Read only the durable cleanup owners before taking desktop/config/runtime
// locks, so an interrupted removal retains the original account admission.
func (m *Manager) removalAdmissionOwners(id model.MountID) ([]ownership, error) {
	name := m.removalPath(id)
	if err := platform.CheckNoSymlinks(name); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(name)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record removalRecord
	if len(raw) > 64<<10 || json.Unmarshal(raw, &record) != nil || record.Schema != 1 || record.Mount != id {
		return nil, ErrConfig
	}
	for _, owner := range record.Owners {
		if owner.ConfigFile != m.options.ConfigFile || owner.Scope.MountID != id {
			return nil, ErrConfig
		}
		if err := validateInstallationOwner(owner); err != nil {
			return nil, err
		}
	}
	return record.Owners, nil
}

// DeleteMount removes a clean local mapping and its owned caches. Cloud files
// and the account history repository are outside every deletion path.
func (m *Manager) DeleteMount(ctx context.Context, id model.MountID) error {
	if !validID(string(id)) {
		return ErrConfig
	}
	release, err := m.startLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	initial, err := m.spec(ctx, id)
	if err != nil {
		if !errors.Is(err, ErrConfig) {
			return err
		}
		if _, resolveErr := m.ResolveMount(ctx, string(id)); resolveErr == nil {
			return err
		}
		return m.finishRemoval(ctx, id)
	}
	if err := m.stopCleanRemoval(ctx, initial); err != nil {
		return err
	}
	currentOwner := ownershipFor(m.ConfigFile(), initial)
	knownOwners, err := m.owners(ctx)
	if err != nil {
		return err
	}
	projection, err := m.prepareRemovalAIProjection(ctx, currentOwner, append(knownOwners, currentOwner))
	if err != nil {
		return errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	ctx, admission, err := platform.AdmitHistoryProtection(ctx, m.domain, initial.Profile.IdentityHash, false)
	if err != nil {
		return err
	}
	defer admission()
	intent, err := m.lockRemovalIntent(ctx)
	if err != nil {
		return err
	}
	defer intent()
	spec, err := m.spec(ctx, id)
	if err != nil || ownershipFor(m.ConfigFile(), spec) != currentOwner || spec.Mount.Archived != initial.Mount.Archived {
		return errors.Join(model.ErrVersionChanged, err)
	}
	if err := m.recheckRemovalAIProjection(ctx, projection); err != nil {
		return errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	mount := spec.Mount
	lock, err := privateLock(m.runtimeLockPath(id))
	if err != nil {
		return err
	}
	ok, err := lock.TryLockContext(ctx, 5*time.Millisecond)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPending
	}
	defer lock.Unlock()
	owners, err := m.owners(ctx)
	if err != nil {
		return err
	}
	record := removalRecord{Schema: 1, Mount: id, Cache: spec.Paths.Cache, Mountpoint: mount.Mountpoint}
	seen := map[string]bool{}
	for _, o := range append(owners, ownershipFor(m.options.ConfigFile, spec)) {
		if o.Scope.MountID != id || seen[o.Root] {
			continue
		}
		if o.Scope.ProfileID != spec.Profile.ID || o.Scope.IdentityHash != spec.Profile.IdentityHash || o.Scope.RemoteID != spec.Remote.ID {
			return model.ErrIdentityChanged
		}
		if err := validateInstallationOwner(o); err != nil {
			return err
		}
		seen[o.Root] = true
		if err := m.checkHistoryRootRemoval(ctx, o); err != nil {
			return err
		}
		if err := m.auditRemoval(ctx, o, projection); err != nil {
			return err
		}
		record.Owners = append(record.Owners, o)
	}
	if err := platform.CheckNoSymlinks(record.Cache); err != nil {
		return err
	}
	desktop, err := m.readDesktopState()
	if err != nil {
		return err
	}
	if desktop == nil && mount.Autostart {
		if err := platform.SetStartup(ctx, platform.StartupSpec{ID: string(id), Executable: m.options.Executable}, false); err != nil {
			return err
		}
	}
	// Journal before the config change. On restart the desktop retries cleanup;
	// records whose mapping still exists are deliberately left alone.
	if err := atomicJSON(m.removalPath(id), record); err != nil {
		return err
	}
	disabled := false
	if _, err := m.desktopIntent(ctx, id, &disabled, false); err != nil {
		return err
	}
	if err := m.updateConfig(ctx, func(c *config.Config) error {
		for i, current := range c.Mounts {
			if current.ID != id {
				continue
			}
			if current.RemoteID != mount.RemoteID || current.Mountpoint != mount.Mountpoint {
				return model.ErrVersionChanged
			}
			c.Mounts = append(c.Mounts[:i], c.Mounts[i+1:]...)
			for j := range c.Remotes {
				if c.Remotes[j].ID == mount.RemoteID && c.Remotes[j].AccountRoot {
					c.Remotes[j].MountRemoved = true
				}
			}
			return nil
		}
		return ErrConfig
	}); err != nil {
		return err
	}
	if err := m.finishRemovalRecord(ctx, record, false, map[removalAccount]historyAIProjection{removalAccountOf(currentOwner): projection}); err != nil {
		return errors.Join(ErrCleanupPending, err)
	}
	return nil
}

// Worker control can take shared admission in another process. Finish it
// before taking account exclusion for the local retirement transaction.
func (m *Manager) stopCleanRemoval(ctx context.Context, initial mountSpec) error {
	id := initial.Mount.ID
	ctx, release, err := platform.AdmitHistoryProtection(ctx, m.domain, initial.Profile.IdentityHash, true)
	if err != nil {
		return err
	}
	defer release()
	intent, err := m.desktopIntentLock(ctx)
	if err != nil {
		return err
	}
	defer intent()
	spec, err := m.spec(ctx, id)
	if err != nil || ownershipFor(m.ConfigFile(), initial) != ownershipFor(m.ConfigFile(), spec) {
		return errors.Join(model.ErrVersionChanged, err)
	}
	// Old OS metadata jobs are local-only under the native product policy.
	// Reconcile their complete journals before deciding that cloud work remains.
	var settled int
	err = m.withStore(ctx, id, "/local-metadata/reconcile", struct{}{}, &settled, func(ctx context.Context, s *store.Store) error {
		var e error
		settled, e = s.ReconcileSystemMetadata(ctx)
		return e
	})
	if err != nil && !errors.Is(err, errNoState) {
		return err
	}
	state, err := m.Status(ctx, id)
	if err != nil {
		return err
	}
	if state.Queued > 0 || state.Inflight > 0 || state.Conflicts > 0 || state.VFSPending > 0 {
		return ErrMountUnsynced
	}
	if state.Running && state.History != nil && state.History.Pending > 50 {
		return ErrHistoryPending
	}
	if !spec.Mount.Archived {
		if err := m.stopForRecovery(ctx, id, m.options.ReadyTimeout); err != nil {
			return errors.Join(ErrPending, err)
		}
	}
	return nil
}

// A scheduler can already hold desktop intent while waiting for shared
// account admission. Bound this acquisition so that peer can drain.
func (m *Manager) lockRemovalIntent(ctx context.Context) (func(), error) {
	limited, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	release, err := m.desktopIntentLock(limited)
	if err != nil {
		return nil, errors.Join(ErrPending, err)
	}
	return release, nil
}

func (m *Manager) auditRemoval(ctx context.Context, o ownership, projection historyAIProjection) error {
	if err := platform.CheckNoSymlinks(o.Root); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(o.Root, "store.db")); os.IsNotExist(err) {
		return auditUninitializedRemoval(o)
	} else if err != nil {
		return err
	}
	if projection.references == nil {
		return ErrHistoryProtectionSnapshot
	}
	if pending, err := offlineCachePending(o); err != nil || pending {
		return errors.Join(ErrMountUnsynced, err)
	}
	s, err := m.openHistoryStore(ctx, o, store.Options{}, false)
	if err != nil {
		return err
	}
	defer s.Close()
	jobs, err := s.Pending(ctx)
	if err != nil {
		return err
	}
	conflicts, err := s.Conflicts(ctx)
	if err != nil {
		return err
	}
	namespace, err := s.PendingNamespace(ctx)
	if err != nil {
		return err
	}
	actions, err := s.NamespaceActions(ctx)
	if err != nil {
		return err
	}
	creates, err := s.PendingCreates(ctx)
	if err != nil {
		return err
	}
	pubs, err := s.PendingPublications(ctx)
	if err != nil {
		return err
	}
	if len(jobs)+len(conflicts)+len(namespace)+len(actions)+len(creates)+len(pubs) > 0 {
		return ErrMountUnsynced
	}
	if err := s.Validate(ctx); err != nil {
		return err
	}
	if err := s.ResolveLocalAIRetirementReceipts(ctx, time.Now().UTC()); err != nil {
		return err
	}
	evidence, err := s.AIRetirementEvidence(ctx)
	if err != nil {
		return err
	}
	if !validRetiredAI(o.Scope, evidence) {
		return ErrHistoryProtectionSnapshot
	}
	handoffs, err := s.ArchiveAIRetirementHistory(ctx, projection.references, projection.artifacts)
	if err != nil {
		return errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	status, err := s.HistoryStatus(ctx)
	if err != nil || status.Pending == 0 && len(handoffs) == 0 {
		return err
	}
	ordinaryPending := status.Pending
	for _, event := range handoffs {
		if event.Sequence > status.Archived && ordinaryPending > 0 {
			ordinaryPending--
		}
	}
	if ordinaryPending > 50 {
		return ErrHistoryPending
	}
	r, err := m.historyRepository(ctx, o.Scope.ProfileID)
	if err != nil {
		return errors.Join(ErrHistoryPending, err)
	}
	for status.Pending != 0 {
		result, err := r.Ingest(ctx, s)
		if err != nil {
			return errors.Join(ErrHistoryPending, err)
		}
		next, err := s.HistoryStatus(ctx)
		if err != nil || next.Pending >= status.Pending || result.Acknowledged+result.Archived == 0 {
			return errors.Join(ErrHistoryPending, err)
		}
		status = next
	}
	return verifyAIRemovalArchive(ctx, r, handoffs)
}

func (m *Manager) finishRemoval(ctx context.Context, id model.MountID) error {
	name := m.removalPath(id)
	if err := platform.CheckNoSymlinks(name); err != nil {
		return err
	}
	b, err := os.ReadFile(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var r removalRecord
	if len(b) > 64<<10 || json.Unmarshal(b, &r) != nil || r.Schema != 1 || r.Mount != id {
		return ErrConfig
	}
	owners, err := m.removalAdmissionOwners(id)
	if err != nil || aiRootDigest(r.Owners) != aiRootDigest(owners) {
		return errors.Join(model.ErrVersionChanged, err)
	}
	projections := map[removalAccount]historyAIProjection{}
	var identities []string
	for _, owner := range owners {
		key := removalAccountOf(owner)
		if _, seen := projections[key]; seen {
			continue
		}
		projection, err := m.prepareRemovalAIProjection(ctx, owner, owners)
		if err != nil {
			return errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		identities = append(identities, key.identity)
		projections[key] = projection
	}
	ctx, admission, err := m.admitHistoryIdentitiesWithMode(ctx, identities, false)
	if err != nil {
		return err
	}
	defer admission()
	intent, err := m.lockRemovalIntent(ctx)
	if err != nil {
		return err
	}
	defer intent()
	latest, err := os.ReadFile(name)
	if err != nil || string(b) != string(latest) {
		return errors.Join(model.ErrVersionChanged, err)
	}
	for _, projection := range projections {
		if err := m.recheckRemovalAIProjection(ctx, projection); err != nil {
			return errors.Join(ErrHistoryProtectionSnapshot, err)
		}
	}
	lock, err := privateLock(m.runtimeLockPath(id))
	if err != nil {
		return err
	}
	defer lock.Close()
	ok, err := lock.TryLockContext(ctx, 5*time.Millisecond)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPending
	}
	return m.finishRemovalRecord(ctx, r, true, projections)
}

func (m *Manager) finishRemovalRecord(ctx context.Context, r removalRecord, resumed bool, projections map[removalAccount]historyAIProjection) error {
	c, err := m.LoadConfig(ctx)
	if err != nil {
		return err
	}
	for _, mount := range c.Mounts {
		if mount.ID == r.Mount {
			return ErrPending
		}
	}
	if r.Schema != 1 || !validID(string(r.Mount)) || !filepath.IsAbs(r.Cache) || filepath.Base(r.Cache) != string(r.Mount) {
		return ErrConfig
	}
	for _, o := range r.Owners {
		if o.ConfigFile != m.options.ConfigFile || o.Scope.MountID != r.Mount {
			return ErrConfig
		}
		if err := validateInstallationOwner(o); err != nil {
			return err
		}
		if err := platform.CheckNoSymlinks(o.Root); err != nil {
			return err
		}
	}
	if err := platform.CheckNoSymlinks(r.Cache); err != nil {
		return err
	}
	for _, owner := range r.Owners {
		if resumed {
			root, err := m.historyRemovalRoot(ctx, owner)
			if err != nil {
				return err
			}
			// A previous version may have removed the mapping before the
			// receipt audit existed. Recheck the still-owned Store.
			projection := projections[removalAccountOf(owner)]
			if root.State == "ready" {
				if err := m.auditRemoval(ctx, owner, projection); err != nil {
					return err
				}
			} else if root.State == "retired" {
				if err := m.verifyRetiredAIRemoval(ctx, owner, root, projection); err != nil {
					return err
				}
			}
		}
		if err := m.retireRemovedHistoryRoot(ctx, owner); err != nil {
			return err
		}
	}
	// Keep the config discoverable after its last owner is removed. Lock files
	// retain their inode and are never unlinked while another process may use it.
	if err := atomicJSON(filepath.Join(m.ownerDir(), "config.ref"), configReference{Schema: 1, ConfigFile: m.options.ConfigFile}); err != nil {
		return err
	}
	// Remove ownership first; interrupted deletion must never leave an owner
	// pointing to a removed database and block a later installer audit.
	for _, o := range r.Owners {
		name := filepath.Join(m.ownerDir(), string(r.Mount)+"-"+hashPath(o.Root)+".json")
		if err := platform.CheckNoSymlinks(name); err != nil {
			return err
		}
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := platform.SyncDir(m.ownerDir()); err != nil {
		return err
	}
	for _, o := range r.Owners {
		if err := os.RemoveAll(o.Root); err != nil {
			return err
		}
		if err := platform.SyncDir(filepath.Dir(o.Root)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.RemoveAll(r.Cache); err != nil {
		return err
	}
	if err := platform.SyncDir(filepath.Dir(r.Cache)); err != nil && !os.IsNotExist(err) {
		return err
	}
	// A mountpoint is a user-selected location, not an owned recursive cache.
	if filepath.IsAbs(r.Mountpoint) && platform.CheckNoSymlinks(r.Mountpoint) == nil {
		if info, err := os.Lstat(r.Mountpoint); err == nil && info.IsDir() {
			_ = os.Remove(r.Mountpoint)
		}
	}
	if err := os.Remove(m.removalPath(r.Mount)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return platform.SyncDir(filepath.Dir(m.removalPath(r.Mount)))
}

// Before a Store exists, failed startup may leave only these owned diagnostics.
// Unknown content, cache bytes and symlinks remain protected by default.
func auditUninitializedRemoval(o ownership) error {
	entries, err := os.ReadDir(o.Root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := filepath.Join(o.Root, entry.Name())
		if err := platform.CheckNoSymlinks(name); err != nil {
			return err
		}
		switch entry.Name() {
		case "last-state.json":
			if err := installationRegular(name); err != nil {
				return err
			}
			info, err := os.Stat(name)
			if err != nil {
				return err
			}
			if info.Size() > 64<<10 {
				return ErrConfig
			}
			b, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			var state map[string]string
			if json.Unmarshal(b, &state) != nil || len(state) != 1 {
				return ErrConfig
			}
			if _, ok := state["last_error"]; !ok {
				return ErrConfig
			}
		case "ipc.json":
			if _, _, err := readEndpointAt(o.Root, o.Scope.MountID, o.ConfigFile); err != nil {
				return err
			}
		case "ipc.key":
			if err := installationRegular(name); err != nil {
				return err
			}
			info, err := os.Stat(name)
			if err != nil {
				return err
			}
			if info.Size() != 64 {
				return ErrConfig
			}
			b, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			if _, err := hex.DecodeString(string(b)); err != nil {
				return ErrConfig
			}
		case "transport":
			if err := installationUnusedRoot(name); err != nil {
				return err
			}
		case "logs":
			logs, err := os.ReadDir(name)
			if err != nil {
				return err
			}
			for _, log := range logs {
				file := filepath.Join(name, log.Name())
				if err := installationRegular(file); err != nil {
					return err
				}
				switch log.Name() {
				case "worker.stderr.log":
				case "events.jsonl":
					events, err := readLogs(file)
					if err != nil {
						return err
					}
					for _, event := range events {
						if event.MountID != o.Scope.MountID {
							return ErrConfig
						}
					}
				default:
					return ErrConfig
				}
			}
		default:
			return ErrConfig
		}
	}
	return nil
}

func (m *Manager) retryRemovals(ctx context.Context) {
	dir := filepath.Join(m.ownerDir(), "removals")
	if platform.CheckNoSymlinks(dir) != nil {
		return
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		id := model.MountID(f.Name()[:len(f.Name())-len(filepath.Ext(f.Name()))])
		if f.IsDir() || filepath.Ext(f.Name()) != ".json" || !validID(string(id)) {
			continue
		}
		// DeleteMount acquires the same domain/intent/run ownership as a user call.
		if _, err := m.ResolveMount(ctx, string(id)); err == nil {
			continue
		}
		_ = m.DeleteMount(ctx, id)
	}
}
