package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

var ErrHistoryProtectionSnapshot = errors.New("history protection snapshot unavailable")

// The caller owns the outer lifecycle lease. Admit all affected accounts in a
// stable order before config/runtime/Store locks, retaining that same context.
func (m *Manager) admitHistoryIdentities(ctx context.Context, identities []string) (context.Context, func(), error) {
	return m.admitHistoryIdentitiesWithMode(ctx, identities, true)
}

func (m *Manager) admitHistoryIdentitiesWithMode(ctx context.Context, identities []string, shared bool) (context.Context, func(), error) {
	unique := map[string]bool{}
	for _, id := range identities {
		unique[id] = true
	}
	ordered := make([]string, 0, len(unique))
	for id := range unique {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	releases := []func(){}
	finish := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, identity := range ordered {
		owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, identity, shared)
		if err != nil {
			finish()
			return nil, nil, err
		}
		ctx = owned
		releases = append(releases, release)
	}
	return ctx, finish, nil
}

// Runtime locks are config-local while the physical Store may have registered
// config aliases. Retain all other alias owners through startup so an attempted
// second worker cannot replace a live root's authenticated endpoint before its
// later Store.Open discovers the original worker.lock is busy.
func (m *Manager) lockHistoryRootAliases(ctx context.Context, owner ownership) (func(), error) {
	c, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
	if err != nil {
		return nil, err
	}
	return m.lockHistoryAliases(ctx, owner, c.Roots)
}

func (m *Manager) lockHistoryAliases(ctx context.Context, owner ownership, roots []historyRoot) (func(), error) {
	aliases := []ownership{}
	for _, root := range roots {
		if root.Owner.Root == owner.Root && root.Owner.ConfigFile != owner.ConfigFile {
			if root.Owner.Scope != owner.Scope {
				return nil, model.ErrIdentityChanged
			}
			aliases = append(aliases, root.Owner)
		}
	}
	sort.Slice(aliases, func(i, j int) bool { return aliases[i].ConfigFile < aliases[j].ConfigFile })
	releases := []func(){}
	finish := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, alias := range aliases {
		if err := ctx.Err(); err != nil {
			finish()
			return nil, err
		}
		other := &Manager{domain: m.domain, options: Options{ConfigFile: alias.ConfigFile}}
		lock, e := privateLock(other.runtimeLockPath(alias.Scope.MountID))
		if e != nil {
			finish()
			return nil, e
		}
		ok, e := lock.TryLock()
		if e != nil || !ok {
			lock.Close()
			finish()
			if e != nil {
				return nil, e
			}
			return nil, ErrPending
		}
		releases = append(releases, func() { _ = lock.Close() })
	}
	return finish, nil
}

type historyOwnerSnapshot struct {
	Snapshot       model.HistoryProtectionSnapshot
	WorkerInstance string
	Offline        bool
}

func historyOwnerSnapshotRequest(o ownership, fence, source string) model.HistoryProtectionRequest {
	raw, _ := json.Marshal(o.Scope)
	h := sha256.Sum256(raw)
	return model.HistoryProtectionRequest{ProfileID: o.Scope.ProfileID, MountID: o.Scope.MountID, IdentityHash: o.Scope.IdentityHash, Root: o.Root, ScopeHash: hex.EncodeToString(h[:]), Fence: fence, ExpectedSource: source}
}

func validHistoryOwnerSnapshot(req model.HistoryProtectionRequest, snap model.HistoryProtectionSnapshot) bool {
	return snap.SchemaVersion == 1 && snap.ProfileID == req.ProfileID && snap.MountID == req.MountID && snap.IdentityHash == req.IdentityHash && snap.Root == req.Root && snap.ScopeHash == req.ScopeHash && snap.Fence == req.Fence && validID(snap.Instance) && snap.Revision > 0 && snap.Protection.Source == req.ExpectedSource && validID(snap.Protection.Source) && (req.ExpectedInstance == "" || req.ExpectedInstance == snap.Instance)
}

// snapshotHistoryOwner never resolves through the mutable current config. The
// caller supplies a validated historical root, source and current publication
// fence while holding account exclusion. RPC reads do not re-enter that barrier.
// Lost RPC access grants no database access: both original runtime and Store
// ownership must be acquired without waiting before an offline read is possible.
func (m *Manager) snapshotHistoryOwner(ctx context.Context, o ownership, req model.HistoryProtectionRequest) (out historyOwnerSnapshot, err error) {
	waiting := func(err error) (historyOwnerSnapshot, error) {
		return historyOwnerSnapshot{}, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	if err = ctx.Err(); err != nil {
		return waiting(err)
	}
	expected := historyOwnerSnapshotRequest(o, req.Fence, req.ExpectedSource)
	expected.ExpectedInstance = req.ExpectedInstance
	if o.SchemaVersion != 1 || !filepath.IsAbs(o.ConfigFile) || filepath.Clean(o.ConfigFile) != o.ConfigFile || !filepath.IsAbs(o.Root) || filepath.Clean(o.Root) != o.Root || filepath.Base(o.Root) != string(o.Scope.MountID) || filepath.Base(filepath.Dir(o.Root)) != "mounts" || o.VFSRoot != filepath.Join(o.Root, "vfs") || !validID(string(o.Scope.MountID)) || !validID(string(o.Scope.ProfileID)) || !validID(string(o.Scope.RemoteID)) || o.Scope.IdentityHash == "" || o.Scope.FolderToken == "" || expected != req || !validID(req.Fence) || !validID(req.ExpectedSource) {
		return waiting(ErrConfig)
	}
	ep, key, endpointErr := readEndpointAt(o.Root, o.Scope.MountID, o.ConfigFile)
	if endpointErr == nil {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = callEndpoint(readCtx, ep, key, "/history/protection-snapshot", req, &out.Snapshot)
		cancel()
		if err == nil {
			if !validHistoryOwnerSnapshot(req, out.Snapshot) {
				return waiting(ErrInstanceChanged)
			}
			out.WorkerInstance = ep.InstanceID
			return out, nil
		}
	}
	if err = ctx.Err(); err != nil {
		return waiting(err)
	}
	other := &Manager{domain: m.domain, options: Options{ConfigFile: o.ConfigFile}}
	lock, err := privateLock(other.runtimeLockPath(o.Scope.MountID))
	if err != nil {
		return waiting(err)
	}
	defer lock.Close()
	ok, err := lock.TryLock()
	if err != nil {
		return waiting(err)
	}
	if !ok {
		return waiting(ErrPending)
	}
	out.Snapshot, err = store.ReadHistoryProtectionSnapshot(ctx, o.Root, o.Scope, req)
	if err != nil {
		return waiting(err)
	}
	if !validHistoryOwnerSnapshot(req, out.Snapshot) {
		return waiting(ErrInstanceChanged)
	}
	out.Offline = true
	return out, nil
}
