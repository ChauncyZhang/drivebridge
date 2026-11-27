package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

var ErrHistoryProtectionSnapshot = errors.New("history protection snapshot unavailable")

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
